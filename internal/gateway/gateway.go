// Package gateway exposes the servers of a profile as one MCP endpoint and
// records every tool call in the local usage log.
package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/tk103331/mymcp/internal/secrets"
	"github.com/tk103331/mymcp/internal/store"
	"github.com/yosida95/uritemplate/v3"
)

// Version is reported to MCP clients as the gateway's version. Release
// builds set it with -ldflags -X, so keep it a variable.
var Version = "0.1.0"

const (
	defaultToolThreshold = 10
	reapEvery            = 30 * time.Second
	defaultRefresh       = 5 * time.Second
	defaultCallTimeout   = 50 * time.Second
	// retryEvery is how long the gateway waits before it tries a server
	// that failed again.
	retryEvery = 30 * time.Second
	// discoverEvery is how often the tools of a running server are listed
	// again, so a server that changes its tools is followed.
	discoverEvery = 30 * time.Second
)

// The two tools a client is given in place of every tool, once a profile has
// more tools than it should send on every request.
const (
	findToolName = "mymcp_find_tools"
	callToolName = "mymcp_call_tool"
)

// Options builds one profile's gateway.
type Options struct {
	Profile string
	Store   *store.DB
	Secrets *secrets.Store
	// Pool is the connection pool every profile shares. One is built when
	// it is not given.
	Pool    *Pool
	BaseURL string
	// ToolSearch exposes find_tools/call_tool instead of every tool once a
	// profile has more than ToolSearchThreshold tools.
	ToolSearch          bool
	ToolSearchThreshold int
	// CallTimeout is how long one tool call may take.
	CallTimeout time.Duration
	// RefreshInterval is how often the gateway looks at the registry for
	// servers that were added, edited or removed.
	RefreshInterval time.Duration
}

// Gateway is the MCP server of one profile.
type Gateway struct {
	profile     string
	store       *store.DB
	secrets     *secrets.Store
	pool        *Pool
	baseURL     string
	mcp         *server.MCPServer
	upstreams   map[string]*upstream
	servers     map[string]*store.Server
	attempts    map[string]time.Time
	discoveries map[string]time.Time
	routes      map[string]route
	prompts     map[string]promptRoute
	resources   map[string]resourceRoute
	templates   map[string]templateRoute
	views       []serverView
	errors      map[string]string
	state       string
	search      bool
	sessions    map[string]server.ClientSession
	levels      map[string]mcp.LoggingLevel
	toolSearch  bool
	threshold   int
	callTimeout time.Duration
	refresh     time.Duration
	stop        chan struct{}
	closed      bool
	syncWg      sync.WaitGroup
	closeOnce   sync.Once
	mu          sync.RWMutex
}

type route struct {
	upstream  *upstream
	tool      string
	name      string
	server    string
	localOnly bool
}

// promptRoute is one of a server's prompts behind its gateway name.
type promptRoute struct {
	prompt    mcp.Prompt
	server    string
	localOnly bool
}

// resourceRoute is one of a server's resources behind its gateway URI.
type resourceRoute struct {
	resource  mcp.Resource
	server    string
	localOnly bool
}

// templateRoute is one of a server's resource templates behind its
// gateway URI template.
type templateRoute struct {
	template  mcp.ResourceTemplate
	server    string
	localOnly bool
}

// gatewayResourceURI is the URI a server's resource is given on the
// gateway: mymcp://<server>/<original URI>. The server sits in the URI's
// host slot, so the original URI is everything after its first slash.
func gatewayResourceURI(server, uri string) string {
	return "mymcp://" + server + "/" + uri
}

// splitResourceURI finds the server and the original URI behind a gateway
// resource URI.
func splitResourceURI(gwURI string) (server, uri string, ok bool) {
	rest, found := strings.CutPrefix(gwURI, "mymcp://")
	if !found {
		return "", "", false
	}
	server, uri, found = strings.Cut(rest, "/")
	if !found || server == "" || uri == "" {
		return "", "", false
	}
	return server, uri, true
}

// ToolInfo describes one aggregated tool for inspection and debugging.
type ToolInfo struct {
	Name        string          `json:"name"`
	Server      string          `json:"server"`
	Tool        string          `json:"tool"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema,omitempty"`
}

// ServerDetail is one upstream server's live capabilities. Lists that the
// server does not advertise are left empty and their Supported flag false.
type ServerDetail struct {
	Server             string                 `json:"server"`
	Profile            string                 `json:"profile"`
	Info               mcp.Implementation     `json:"info"`
	Instructions       string                 `json:"instructions,omitempty"`
	ToolsSupported     bool                   `json:"toolsSupported"`
	PromptsSupported   bool                   `json:"promptsSupported"`
	ResourcesSupported bool                   `json:"resourcesSupported"`
	Tools              []mcp.Tool             `json:"tools,omitempty"`
	Prompts            []mcp.Prompt           `json:"prompts,omitempty"`
	Resources          []mcp.Resource         `json:"resources,omitempty"`
	ResourceTemplates  []mcp.ResourceTemplate `json:"resourceTemplates,omitempty"`
	Errors             map[string]string      `json:"errors,omitempty"`
}

// HasServer says whether the profile runs the named server.
func (g *Gateway) HasServer(name string) bool {
	g.mu.RLock()
	defer g.mu.RUnlock()
	_, ok := g.upstreams[name]
	return ok
}

// ServerDetail starts the upstream when needed and returns its tools,
// prompts, resources and resource templates.
func (g *Gateway) ServerDetail(ctx context.Context, server string) (*ServerDetail, error) {
	g.mu.RLock()
	up := g.upstreams[server]
	g.mu.RUnlock()
	if up == nil {
		return nil, fmt.Errorf("server %q not found in profile %q", server, g.profile)
	}
	if err := up.connect(g.secrets); err != nil {
		return nil, err
	}
	up.mu.Lock()
	up.inFlight++
	up.lastUsed = time.Now()
	mcpClient := up.client
	info := up.info
	caps := up.capabilities
	instructions := up.instructions
	tools := append([]mcp.Tool(nil), up.tools...)
	up.mu.Unlock()
	defer func() {
		up.mu.Lock()
		up.inFlight--
		up.mu.Unlock()
	}()
	detail := &ServerDetail{
		Server: server, Profile: g.profile, Info: info, Instructions: instructions,
		Tools: tools, ToolsSupported: caps.Tools != nil || len(tools) > 0,
		PromptsSupported: caps.Prompts != nil, ResourcesSupported: caps.Resources != nil,
	}
	if caps.Prompts != nil {
		callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		result, err := mcpClient.ListPrompts(callCtx, mcp.ListPromptsRequest{})
		cancel()
		if err != nil {
			detail.Errors = addDetailError(detail.Errors, "prompts", err)
		} else if result != nil {
			detail.Prompts = result.Prompts
		}
	}
	if caps.Resources != nil {
		callCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		result, err := mcpClient.ListResources(callCtx, mcp.ListResourcesRequest{})
		cancel()
		if err != nil {
			detail.Errors = addDetailError(detail.Errors, "resources", err)
		} else if result != nil {
			detail.Resources = result.Resources
		}
		callCtx, cancel = context.WithTimeout(ctx, 10*time.Second)
		templates, err := mcpClient.ListResourceTemplates(callCtx, mcp.ListResourceTemplatesRequest{})
		cancel()
		if err != nil {
			detail.Errors = addDetailError(detail.Errors, "resourceTemplates", err)
		} else if templates != nil {
			detail.ResourceTemplates = templates.ResourceTemplates
		}
	}
	return detail, nil
}

func addDetailError(errors map[string]string, key string, err error) map[string]string {
	if errors == nil {
		errors = map[string]string{}
	}
	errors[key] = err.Error()
	return errors
}

// New starts every enabled server of the profile, discovers its tools and
// registers one aggregated MCP surface.
func New(opts Options) (*Gateway, error) {
	threshold := opts.ToolSearchThreshold
	if threshold <= 0 {
		threshold = defaultToolThreshold
	}
	callTimeout := opts.CallTimeout
	if callTimeout <= 0 {
		callTimeout = defaultCallTimeout
	}
	refresh := opts.RefreshInterval
	if refresh == 0 {
		refresh = defaultRefresh
	}
	if refresh < 0 {
		refresh = 0
	}
	pool := opts.Pool
	if pool == nil {
		pool = NewPool(opts.Secrets)
	}
	g := &Gateway{
		profile:     opts.Profile,
		store:       opts.Store,
		secrets:     opts.Secrets,
		pool:        pool,
		baseURL:     opts.BaseURL,
		upstreams:   map[string]*upstream{},
		servers:     map[string]*store.Server{},
		attempts:    map[string]time.Time{},
		discoveries: map[string]time.Time{},
		routes:      map[string]route{},
		prompts:     map[string]promptRoute{},
		resources:   map[string]resourceRoute{},
		templates:   map[string]templateRoute{},
		errors:      map[string]string{},
		sessions:    map[string]server.ClientSession{},
		levels:      map[string]mcp.LoggingLevel{},
		toolSearch:  opts.ToolSearch,
		threshold:   threshold,
		callTimeout: callTimeout,
		refresh:     refresh,
		stop:        make(chan struct{}),
	}
	g.mcp = server.NewMCPServer("mymcp", Version,
		server.WithToolCapabilities(true),
		// The gateway also stands in for its servers' prompts and
		// resources, even when the profile has none of them yet.
		server.WithPromptCapabilities(true),
		server.WithResourceCapabilities(false, true),
		server.WithLogging(),
		server.WithHooks(g.hooks()),
	)
	g.sync(context.Background())
	// The pool reaps idle connections for every profile at once.
	go g.refreshLoop()
	return g, nil
}

// hooks are the gateway's own answers to what a client asks.
func (g *Gateway) hooks() *server.Hooks {
	hooks := &server.Hooks{}
	// The client is told what is behind the endpoint.
	hooks.AddAfterInitialize(func(ctx context.Context, id any, message *mcp.InitializeRequest, result *mcp.InitializeResult) {
		result.Instructions = g.instructionsFor(RemoteFromContext(ctx))
	})
	// A client that sends every tool on every request is given two tools in
	// their place, once the profile has more tools than that is worth.
	hooks.AddAfterListTools(func(ctx context.Context, id any, message *mcp.ListToolsRequest, result *mcp.ListToolsResult) {
		g.mu.RLock()
		routes := g.routes
		views := g.views
		search := g.search
		g.mu.RUnlock()
		remote := RemoteFromContext(ctx)
		if remote {
			// A caller on another computer is not given servers that act
			// as this computer's user.
			visible := result.Tools[:0]
			for _, tool := range result.Tools {
				if r, ok := routes[tool.Name]; ok && r.localOnly {
					continue
				}
				visible = append(visible, tool)
			}
			result.Tools = visible
		}
		if !search {
			return
		}
		tools := []mcp.Tool{findTool(g.visibleViews(remote, views)), callTool(views)}
		// Tools a server marks as always loaded are never deferred behind
		// a tool search: Claude Code and Antigravity keep them whole.
		for _, tool := range g.alwaysLoadedTools() {
			if r, ok := routes[tool.Name]; remote && ok && r.localOnly {
				continue
			}
			tools = append(tools, tool)
		}
		result.Tools = tools
	})
	// A caller on another computer is not given the prompts and resources
	// of servers that act as this computer's user either.
	hooks.AddAfterListPrompts(func(ctx context.Context, id any, message *mcp.ListPromptsRequest, result *mcp.ListPromptsResult) {
		if !RemoteFromContext(ctx) {
			return
		}
		g.mu.RLock()
		prompts := g.prompts
		g.mu.RUnlock()
		visible := result.Prompts[:0]
		for _, prompt := range result.Prompts {
			if r, ok := prompts[prompt.Name]; ok && r.localOnly {
				continue
			}
			visible = append(visible, prompt)
		}
		result.Prompts = visible
	})
	hooks.AddAfterListResources(func(ctx context.Context, id any, message *mcp.ListResourcesRequest, result *mcp.ListResourcesResult) {
		if !RemoteFromContext(ctx) {
			return
		}
		g.mu.RLock()
		resources := g.resources
		g.mu.RUnlock()
		visible := result.Resources[:0]
		for _, resource := range result.Resources {
			if r, ok := resources[resource.URI]; ok && r.localOnly {
				continue
			}
			visible = append(visible, resource)
		}
		result.Resources = visible
	})
	hooks.AddAfterListResourceTemplates(func(ctx context.Context, id any, message *mcp.ListResourceTemplatesRequest, result *mcp.ListResourceTemplatesResult) {
		if !RemoteFromContext(ctx) {
			return
		}
		g.mu.RLock()
		templates := g.templates
		g.mu.RUnlock()
		visible := result.ResourceTemplates[:0]
		for _, template := range result.ResourceTemplates {
			raw := ""
			if template.URITemplate != nil {
				raw = template.URITemplate.Raw()
			}
			if r, ok := templates[raw]; ok && r.localOnly {
				continue
			}
			visible = append(visible, template)
		}
		result.ResourceTemplates = visible
	})
	// The clients that listen for what the gateway says.
	hooks.AddOnRegisterSession(func(ctx context.Context, session server.ClientSession) {
		g.mu.Lock()
		g.sessions[session.SessionID()] = session
		g.mu.Unlock()
	})
	hooks.AddOnUnregisterSession(func(ctx context.Context, session server.ClientSession) {
		g.mu.Lock()
		delete(g.sessions, session.SessionID())
		delete(g.levels, session.SessionID())
		g.mu.Unlock()
	})
	// A client can set the level of log lines it wants from its calls.
	hooks.AddAfterSetLevel(func(ctx context.Context, id any, message *mcp.SetLevelRequest, result *mcp.EmptyResult) {
		session := server.ClientSessionFromContext(ctx)
		if session == nil {
			return
		}
		g.mu.Lock()
		g.levels[session.SessionID()] = message.Params.Level
		g.mu.Unlock()
	})
	return hooks
}

// alwaysLoadedTools are the tools a server marks as never deferred behind a
// tool search. They are listed beside the two tools of the search itself.
func (g *Gateway) alwaysLoadedTools() []mcp.Tool {
	g.mu.RLock()
	routes := g.routes
	g.mu.RUnlock()
	names := make([]string, 0, len(routes))
	for name := range routes {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]mcp.Tool, 0, len(names))
	for _, name := range names {
		r := routes[name]
		tool, ok := r.upstream.toolNamed(r.tool)
		if !ok || !alwaysLoaded(tool) {
			continue
		}
		tool.Name = name
		out = append(out, tool)
	}
	return out
}

// alwaysLoaded says whether a server marked a tool as never deferred.
func alwaysLoaded(tool mcp.Tool) bool {
	if tool.Meta == nil {
		return false
	}
	return tool.Meta.AdditionalFields["anthropic/alwaysLoad"] == true ||
		tool.Meta.AdditionalFields["antigravity/alwaysLoad"] == true
}

// notifyListsChanged tells the clients that listen that what the profile
// serves changed. mcp-go already told the sessions it knows are
// initialized; a Streamable HTTP listening session is not one of them, so
// it is told here.
func (g *Gateway) notifyListsChanged() {
	g.mu.RLock()
	sessions := make([]server.ClientSession, 0, len(g.sessions))
	for _, session := range g.sessions {
		if session.Initialized() {
			continue
		}
		sessions = append(sessions, session)
	}
	g.mu.RUnlock()
	for _, method := range []string{
		"notifications/tools/list_changed",
		"notifications/prompts/list_changed",
		"notifications/resources/list_changed",
	} {
		notification := mcp.JSONRPCNotification{
			JSONRPC:      mcp.JSONRPC_VERSION,
			Notification: mcp.Notification{Method: method},
		}
		for _, session := range sessions {
			select {
			case session.NotificationChannel() <- notification:
			default:
				// The client is not keeping up: it will list again.
			}
		}
	}
}

// sync brings the profile's servers in line with the registry: servers that
// were added are started, servers that were edited are started again and
// servers that were removed are ended.
func (g *Gateway) sync(ctx context.Context) {
	g.syncWg.Add(1)
	defer g.syncWg.Done()
	g.mu.RLock()
	shuttingDown := g.closed
	g.mu.RUnlock()
	if shuttingDown {
		return
	}
	servers, err := g.store.ServersForProfile(ctx, g.profile)
	if err != nil {
		log.Printf("profile %s: %v", g.profile, err)
		return
	}
	wanted := make(map[string]*store.Server, len(servers))
	for _, cfg := range servers {
		wanted[cfg.Name] = cfg
	}

	g.mu.RLock()
	current := make(map[string]*store.Server, len(g.servers))
	for name, cfg := range g.servers {
		current[name] = cfg
	}
	g.mu.RUnlock()

	// Servers that left the profile.
	for name, cfg := range current {
		if _, ok := wanted[name]; ok {
			continue
		}
		g.mu.Lock()
		delete(g.servers, name)
		delete(g.upstreams, name)
		delete(g.errors, name)
		delete(g.attempts, name)
		delete(g.discoveries, name)
		g.mu.Unlock()
		g.pool.release(cfg)
	}

	// Servers that came or changed, or whose tools are due for a new list.
	type opened struct {
		name       string
		up         *upstream
		err        error
		rediscover bool
	}
	results := make(chan opened, len(servers))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	for _, cfg := range servers {
		cfg := cfg
		old, existed := current[cfg.Name]
		switch {
		case existed && configFingerprint(old) == configFingerprint(cfg):
			// The server is the same: keep it, unless it failed, in which
			// case it is tried again now and then.
			g.mu.RLock()
			up, running := g.upstreams[cfg.Name]
			last := g.attempts[cfg.Name]
			discovered := g.discoveries[cfg.Name]
			g.mu.RUnlock()
			if running {
				if time.Since(discovered) < discoverEvery {
					continue
				}
				// A running server may have changed its tools without
				// saying so: list them again now and then.
				wg.Add(1)
				go func() {
					defer wg.Done()
					sem <- struct{}{}
					defer func() { <-sem }()
					err := up.discover()
					results <- opened{name: cfg.Name, up: up, err: err, rediscover: true}
				}()
				continue
			}
			if !last.IsZero() && time.Since(last) < retryEvery {
				continue
			}
		case existed:
			// The server was edited: the old one is released and the new
			// settings are used from now on.
			g.pool.release(old)
			g.mu.Lock()
			delete(g.upstreams, cfg.Name)
			delete(g.attempts, cfg.Name)
			delete(g.discoveries, cfg.Name)
			g.mu.Unlock()
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			up, err := g.pool.acquire(cfg)
			if err == nil {
				err = up.discover()
			}
			results <- opened{name: cfg.Name, up: up, err: err}
		}()
	}
	wg.Wait()
	close(results)

	for result := range results {
		g.mu.RLock()
		shuttingDown := g.closed
		g.mu.RUnlock()
		if shuttingDown {
			if result.up != nil && !result.rediscover {
				g.pool.release(wanted[result.name])
			}
			continue
		}
		g.mu.Lock()
		g.servers[result.name] = wanted[result.name]
		g.discoveries[result.name] = time.Now()
		if result.err != nil {
			if result.rediscover {
				// The server is still good; a list that failed once says
				// nothing about the tools it served before.
				g.mu.Unlock()
				log.Printf("server %s tools: %v", result.name, result.err)
				continue
			}
			g.errors[result.name] = result.err.Error()
			g.attempts[result.name] = time.Now()
			delete(g.upstreams, result.name)
			g.mu.Unlock()
			// The server did not join the profile: let go of the pool's
			// connection, so a later try starts with a clean one.
			g.pool.release(wanted[result.name])
			log.Printf("server %s: %v", result.name, result.err)
			continue
		}
		g.upstreams[result.name] = result.up
		g.attempts[result.name] = time.Time{}
		delete(g.errors, result.name)
		g.mu.Unlock()
	}

	// The tool table is only rebuilt when something changed, so a client is
	// not told its tools changed every few seconds.
	g.mu.RLock()
	state := g.stateFingerprintLocked()
	known := g.state
	shuttingDown = g.closed
	g.mu.RUnlock()
	if shuttingDown || state == known {
		return
	}
	g.rebuild()
}

// rebuild makes the tool, prompt and resource tables and the description
// from the servers the profile has now.
func (g *Gateway) rebuild() {
	g.mu.Lock()
	names := make([]string, 0, len(g.upstreams))
	for name := range g.upstreams {
		names = append(names, name)
	}
	sort.Strings(names)
	routes := make(map[string]route, len(g.upstreams))
	promptRoutes := make(map[string]promptRoute, len(g.upstreams))
	resourceRoutes := make(map[string]resourceRoute, len(g.upstreams))
	templateRoutes := make(map[string]templateRoute, len(g.upstreams))
	views := make([]serverView, 0, len(names))
	used := map[string]bool{}
	usedPrompts := map[string]bool{}
	for _, name := range names {
		up := g.upstreams[name]
		disabled := map[string]bool{}
		cfg := g.servers[name]
		if cfg != nil {
			for _, toolName := range cfg.DisabledTools {
				disabled[toolName] = true
			}
		}
		localOnly := cfg != nil && cfg.LocalOnly
		view := serverView{name: name, about: up.about()}
		for _, tool := range up.toolList() {
			if disabled[tool.Name] {
				continue
			}
			routeName := uniqueToolName(used, name, tool.Name)
			routes[routeName] = route{upstream: up, tool: tool.Name, name: routeName,
				server: name, localOnly: localOnly}
			view.tools = append(view.tools, toolView{
				name: routeName, server: name, tool: tool.Name,
				description: tool.Description, schema: tool.InputSchema,
			})
		}
		for _, prompt := range up.promptList() {
			routeName := uniqueToolName(usedPrompts, name, prompt.Name)
			promptRoutes[routeName] = promptRoute{prompt: prompt, server: name, localOnly: localOnly}
		}
		for _, resource := range up.resourceList() {
			gwURI := gatewayResourceURI(name, resource.URI)
			resourceRoutes[gwURI] = resourceRoute{resource: resource, server: name, localOnly: localOnly}
		}
		for _, template := range up.templateList() {
			gwRaw := gatewayResourceURI(name, template.URITemplate.Raw())
			templateRoutes[gwRaw] = templateRoute{template: template, server: name, localOnly: localOnly}
		}
		views = append(views, view)
	}
	g.routes = routes
	g.prompts = promptRoutes
	g.resources = resourceRoutes
	g.templates = templateRoutes
	g.views = views
	g.search = g.toolSearch && len(routes) > g.threshold
	g.state = g.stateFingerprintLocked()
	g.mu.Unlock()
	g.applyTools()
}

// stateFingerprintLocked is what the profile serves now. The caller holds
// the lock.
func (g *Gateway) stateFingerprintLocked() string {
	hash := sha256.New()
	names := make([]string, 0, len(g.servers))
	for name := range g.servers {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		hash.Write([]byte(name))
		hash.Write([]byte(configFingerprint(g.servers[name])))
		up, ok := g.upstreams[name]
		if !ok {
			continue
		}
		hash.Write([]byte(up.about()))
		for _, tool := range up.toolList() {
			// A tool's description or inputSchema may change without its
			// name: hash the whole tool, not just its name.
			raw, _ := json.Marshal(tool)
			hash.Write(raw)
		}
		for _, prompt := range up.promptList() {
			raw, _ := json.Marshal(prompt)
			hash.Write(raw)
		}
		for _, resource := range up.resourceList() {
			raw, _ := json.Marshal(resource)
			hash.Write(raw)
		}
		for _, template := range up.templateList() {
			raw, _ := json.Marshal(template)
			hash.Write(raw)
		}
	}
	return hex.EncodeToString(hash.Sum(nil))
}

// applyTools gives the MCP server the surface the profile has now: tools,
// prompts and resources, each under the gateway's own names. The clients
// are told the lists changed.
func (g *Gateway) applyTools() {
	g.mu.RLock()
	routes := g.routes
	prompts := g.prompts
	resources := g.resources
	templates := g.templates
	views := g.views
	search := g.search
	g.mu.RUnlock()

	names := make([]string, 0, len(routes))
	for name := range routes {
		names = append(names, name)
	}
	sort.Strings(names)
	tools := make([]server.ServerTool, 0, len(names)+2)
	for _, name := range names {
		r := routes[name]
		tool, ok := r.upstream.toolNamed(r.tool)
		if !ok {
			continue
		}
		tool.Name = name
		tools = append(tools, server.ServerTool{Tool: tool, Handler: g.routeHandler(r)})
	}
	if search {
		tools = append(tools,
			server.ServerTool{Tool: findTool(views), Handler: g.findHandler},
			server.ServerTool{Tool: callTool(views), Handler: g.callToolHandler},
		)
	}
	g.mcp.SetTools(tools...)

	promptNames := make([]string, 0, len(prompts))
	for name := range prompts {
		promptNames = append(promptNames, name)
	}
	sort.Strings(promptNames)
	serverPrompts := make([]server.ServerPrompt, 0, len(promptNames))
	for _, name := range promptNames {
		r := prompts[name]
		prompt := r.prompt
		prompt.Name = name
		serverPrompts = append(serverPrompts,
			server.ServerPrompt{Prompt: prompt, Handler: g.promptHandler(r)})
	}
	g.mcp.SetPrompts(serverPrompts...)

	resourceURIs := make([]string, 0, len(resources))
	for uri := range resources {
		resourceURIs = append(resourceURIs, uri)
	}
	sort.Strings(resourceURIs)
	serverResources := make([]server.ServerResource, 0, len(resourceURIs))
	for _, gwURI := range resourceURIs {
		r := resources[gwURI]
		resource := r.resource
		resource.URI = gwURI
		serverResources = append(serverResources,
			server.ServerResource{Resource: resource, Handler: g.resourceReadHandler})
	}
	g.mcp.SetResources(serverResources...)

	templateRaws := make([]string, 0, len(templates))
	for raw := range templates {
		templateRaws = append(templateRaws, raw)
	}
	sort.Strings(templateRaws)
	serverTemplates := make([]server.ServerResourceTemplate, 0, len(templateRaws))
	for _, gwRaw := range templateRaws {
		r := templates[gwRaw]
		// The template has to parse again under the gateway's prefix.
		// One that cannot is dropped, not fatal to the gateway.
		parsed, err := uritemplate.New(gwRaw)
		if err != nil {
			log.Printf("server %s resource template %s: %v", r.server, r.template.Name, err)
			continue
		}
		wrapped := mcp.ResourceTemplate{
			URITemplate: &mcp.URITemplate{Template: parsed},
			Name:        r.template.Name,
			Description: r.template.Description,
			MIMEType:    r.template.MIMEType,
			Annotations: r.template.Annotations,
		}
		serverTemplates = append(serverTemplates,
			server.ServerResourceTemplate{Template: wrapped, Handler: g.resourceReadHandler})
	}
	g.mcp.SetResourceTemplates(serverTemplates...)
	g.notifyListsChanged()
}

// instructions is what the gateway tells a client that asks what is behind
// the endpoint.
func (g *Gateway) instructionsFor(remote bool) string {
	g.mu.RLock()
	views := g.views
	search := g.search
	servers := g.servers
	g.mu.RUnlock()
	description := ""
	if profile, err := g.store.Profile(context.Background(), g.profile); err == nil {
		description = profile.Description
	}
	text := describeInstructions(g.profile, description, g.visibleViews(remote, views), search)
	if remote {
		held := 0
		for _, cfg := range servers {
			if cfg.LocalOnly {
				held++
			}
		}
		if held > 0 {
			text += " " + fmt.Sprintf("%d server(s) that act as this computer's user are hidden from callers that are not local.", held)
		}
	}
	return text
}

// visibleViews are the servers a caller may see. A caller on another
// computer is not given servers marked as local only.
func (g *Gateway) visibleViews(remote bool, views []serverView) []serverView {
	if !remote {
		return views
	}
	g.mu.RLock()
	servers := g.servers
	g.mu.RUnlock()
	out := make([]serverView, 0, len(views))
	for _, view := range views {
		if cfg := servers[view.name]; cfg != nil && cfg.LocalOnly {
			continue
		}
		out = append(out, view)
	}
	return out
}

// uniqueToolName is the name the router gives a server's tool, as no other
// tool shares it.
func uniqueToolName(used map[string]bool, server, tool string) string {
	base := sanitizeName(server) + "__" + sanitizeName(tool)
	if len(base) > 64 {
		base = base[:64]
	}
	name := base
	for i := 2; ; i++ {
		if !used[name] {
			return name
		}
		suffix := fmt.Sprintf("_%d", i)
		if len(base)+len(suffix) > 64 {
			name = base[:64-len(suffix)] + suffix
		} else {
			name = base + suffix
		}
	}
}

func sanitizeName(value string) string {
	var b strings.Builder
	for _, r := range value {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
			b.WriteRune(r)
		default:
			b.WriteByte('_')
		}
	}
	if b.Len() == 0 {
		return "server"
	}
	return b.String()
}

// Tools lists the aggregated tools for the debug page.
func (g *Gateway) Tools() []ToolInfo {
	g.mu.RLock()
	defer g.mu.RUnlock()
	out := make([]ToolInfo, 0, len(g.routes))
	for name, r := range g.routes {
		tool, _ := r.upstream.toolNamed(r.tool)
		schema, _ := json.Marshal(tool.InputSchema)
		out = append(out, ToolInfo{
			Name: name, Server: r.upstream.cfg.Name, Tool: r.tool,
			Description: tool.Description, InputSchema: schema,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Server != out[j].Server {
			return out[i].Server < out[j].Server
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// CallTool invokes an aggregated tool by name, as the gateway does for MCP
// clients, and records the call in the usage log.
func (g *Gateway) CallTool(ctx context.Context, name string, args map[string]any) (*mcp.CallToolResult, error) {
	r, err := g.resolve(name)
	if err != nil {
		return nil, err
	}
	return g.invoke(ctx, r, args, nil)
}

// resolve finds the tool a name names: the name the router gives it, the
// name the server gives it when only one tool has it, or the name the agent
// gives it.
func (g *Gateway) resolve(name string) (route, error) {
	g.mu.RLock()
	defer g.mu.RUnlock()
	if r, ok := g.routes[name]; ok {
		return r, nil
	}
	var matches []route
	for _, candidate := range g.routes {
		if candidate.tool == name {
			matches = append(matches, candidate)
		}
	}
	switch len(matches) {
	case 1:
		return matches[0], nil
	case 0:
	default:
		return route{}, fmt.Errorf("tool %q is ambiguous; use its namespaced name from %s", name, findToolName)
	}
	if found := agentNamed(g.routes, name); len(found) == 1 {
		return found[0], nil
	} else if len(found) > 1 {
		return route{}, fmt.Errorf("tool %q is ambiguous; use its namespaced name from %s", name, findToolName)
	}
	return route{}, fmt.Errorf("tool %q not found; use %s", name, findToolName)
}

// agentNamed are the tools whose name the agent's own name for a tool of
// this router ends with, word for word: a client calls
// mcp__mymcp__server__tool, and the router calls it server__tool.
func agentNamed(routes map[string]route, name string) []route {
	words := strings.FieldsFunc(strings.ToLower(name), func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9')
	})
	if len(words) < 2 {
		return nil
	}
	var found []route
	for _, r := range routes {
		want := strings.Join(strings.FieldsFunc(strings.ToLower(r.name), func(r rune) bool {
			return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9')
		}), "")
		for k := 1; k < len(words); k++ {
			if strings.Join(words[k:], "") == want {
				found = append(found, r)
				break
			}
		}
	}
	return found
}

// findTool is the tool that gives the tools that match what a model looks
// for.
func findTool(views []serverView) mcp.Tool {
	return mcp.NewToolWithRawSchema(findToolName, findDescription(views), json.RawMessage(`{"type":"object","properties":{"query":{"type":"string","description":"Words of what you want done, or a tool's name; empty names every tool"},"server":{"type":"string","description":"Only this server's tools"}}}`))
}

// callTool is the tool that runs a tool by name.
func callTool(views []serverView) mcp.Tool {
	return mcp.NewToolWithRawSchema(callToolName,
		"Runs a tool of the MCP servers behind this one, by the name "+findToolName+" gives it (<server>__<tool>), with arguments as its inputSchema says.",
		json.RawMessage(`{"type":"object","properties":{"name":{"type":"string","description":"The tool's name, <server>__<tool>"},"arguments":{"type":"object","description":"The tool's arguments, as its inputSchema says"}},"required":["name"]}`))
}

// findDescription says what there is behind the router and how to look for
// it, since a model picks a tool by what it is told.
func findDescription(views []serverView) string {
	summary := describeSummary(views)
	how := "Finds the tools of the MCP servers behind this one that match query: words of what you want done, or a tool's name. Gives each match's name, description and parameters (inputSchema); run one with " + callToolName + ". An empty query names every tool."
	if summary == "" {
		return how
	}
	details := describeDetails(views, 1200)
	out := summary + "\n" + how
	if details != "" {
		out += "\n" + details
	}
	return out
}

// findHandler answers find_tools.
func (g *Gateway) findHandler(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	args, _ := request.Params.Arguments.(map[string]any)
	query, _ := args["query"].(string)
	server, _ := args["server"].(string)
	tools := g.visibleToolViews(RemoteFromContext(ctx), server)
	if len(tools) == 0 {
		if server != "" {
			return mcp.NewToolResultText("No server called " + server + " is behind this one. Call " +
				findToolName + " without server for every tool."), nil
		}
		return mcp.NewToolResultText("No MCP server behind this one has a tool now."), nil
	}
	if strings.TrimSpace(query) == "" {
		return mcp.NewToolResultText("Every tool, by name; " + findToolName + " with its name gives its parameters:\n" +
			describeToolLines(tools)), nil
	}
	matches := matchTools(tools, query)
	if len(matches) == 0 {
		return mcp.NewToolResultText(notFound(tools, query)), nil
	}
	full := matches[:min(len(matches), matchFull)]
	specs := make([]map[string]any, 0, len(full))
	for _, tool := range full {
		specs = append(specs, map[string]any{
			"name":        tool.name,
			"description": tool.description,
			"inputSchema": tool.schema,
		})
	}
	raw, _ := json.MarshalIndent(specs, "", "  ")
	out := "Run one with " + callToolName + ", its name and arguments as its inputSchema says.\n" + string(raw)
	if more := matches[len(full):min(len(matches), matchFull+matchMore)]; len(more) > 0 {
		out += "\nAlso matching (" + findToolName + " with a name gives its parameters):\n" + describeToolLines(more)
	}
	return mcp.NewToolResultText(out), nil
}

// notFound says that no tool does what was asked, and what there is.
func notFound(tools []toolView, query string) string {
	said, all := serverCounts(tools, describeMax)
	out := "No tool was found for \"" + query + "\": no tool's name or description has what it asks. " +
		"Don't call a tool that only sounds close. The servers and their tools: " + said + ". "
	if !all {
		out += findToolName + " with an empty query names every tool. "
	}
	if nonASCIILetter(query) && !slicesContainsNonASCII(tools) {
		out += "The tools are named and described in English: " + findToolName + " with English words looks again."
	} else {
		out += findToolName + " with other words, a server or a tool's name looks again."
	}
	return out
}

// slicesContainsNonASCII says whether any of the tools is written in a
// script that is not English.
func slicesContainsNonASCII(tools []toolView) bool {
	for _, tool := range tools {
		if nonASCIILetter(tool.name + " " + tool.server + " " + tool.description) {
			return true
		}
	}
	return false
}

// callToolHandler answers call_tool.
func (g *Gateway) callToolHandler(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	args, _ := request.Params.Arguments.(map[string]any)
	name, _ := args["name"].(string)
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, fmt.Errorf("%s needs the name of the tool to run; %s gives the tools' names", callToolName, findToolName)
	}
	// Forward whatever the client sent; some models send the arguments as
	// a string holding a JSON object.
	arguments := args["arguments"]
	if raw, ok := arguments.(string); ok {
		var parsed any
		if json.Unmarshal([]byte(strings.TrimSpace(raw)), &parsed) == nil {
			arguments = parsed
		}
	}
	r, err := g.resolve(name)
	if err != nil {
		why := fmt.Sprintf("%s could not find a tool called %q.", callToolName, name)
		if near := nearTools(g.visibleToolViews(RemoteFromContext(ctx), ""), name); len(near) > 0 {
			why += " Close to it:\n" + describeToolLines(near[:min(len(near), matchFull)])
		} else {
			why += " " + findToolName + " gives the tools' names."
		}
		return mcp.NewToolResultError(why), nil
	}
	return g.invoke(ctx, r, arguments, request.Params.Meta)
}

// visibleToolViews are the tools a caller may see.
func (g *Gateway) visibleToolViews(remote bool, server string) []toolView {
	g.mu.RLock()
	views := g.views
	servers := g.servers
	g.mu.RUnlock()
	server = strings.TrimSpace(server)
	out := make([]toolView, 0, len(views))
	for _, view := range views {
		if server != "" && !strings.EqualFold(view.name, server) {
			continue
		}
		if remote {
			if cfg := servers[view.name]; cfg != nil && cfg.LocalOnly {
				continue
			}
		}
		out = append(out, view.tools...)
	}
	return out
}

// toolViews are the tools of the profile, or of one server when it is named.
func (g *Gateway) toolViews(server string) []toolView {
	g.mu.RLock()
	defer g.mu.RUnlock()
	server = strings.TrimSpace(server)
	out := make([]toolView, 0, len(g.views))
	for _, view := range g.views {
		if server != "" && !strings.EqualFold(view.name, server) {
			continue
		}
		out = append(out, view.tools...)
	}
	return out
}

func (g *Gateway) routeHandler(r route) server.ToolHandlerFunc {
	return func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return g.invoke(ctx, r, request.Params.Arguments, request.Params.Meta)
	}
}

// promptHandler runs a prompt of one server under the gateway's name.
func (g *Gateway) promptHandler(r promptRoute) server.PromptHandlerFunc {
	return func(ctx context.Context, request mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		if RemoteFromContext(ctx) && r.localOnly {
			return nil, fmt.Errorf("server %s is only available on this computer", r.server)
		}
		g.mu.RLock()
		up := g.upstreams[r.server]
		g.mu.RUnlock()
		if up == nil {
			return nil, fmt.Errorf("server %s is not running", r.server)
		}
		callCtx, cancel := context.WithTimeout(ctx, g.callTimeout)
		defer cancel()
		result, err := up.getPrompt(callCtx, r.prompt.Name, request.Params.Arguments)
		if err != nil {
			return nil, fmt.Errorf("the MCP server %s couldn't provide prompt %s: %w",
				r.server, r.prompt.Name, err)
		}
		return result, nil
	}
}

// resourceReadHandler reads the upstream resource behind a gateway URI,
// whether it was listed or filled from a template.
func (g *Gateway) resourceReadHandler(ctx context.Context, request mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
	server, uri, ok := splitResourceURI(request.Params.URI)
	if !ok {
		return nil, fmt.Errorf("unknown resource %q", request.Params.URI)
	}
	g.mu.RLock()
	up := g.upstreams[server]
	cfg := g.servers[server]
	g.mu.RUnlock()
	if up == nil {
		return nil, fmt.Errorf("unknown resource %q", request.Params.URI)
	}
	if RemoteFromContext(ctx) && cfg != nil && cfg.LocalOnly {
		return nil, fmt.Errorf("server %s is only available on this computer", server)
	}
	callCtx, cancel := context.WithTimeout(ctx, g.callTimeout)
	defer cancel()
	contents, err := up.readResource(callCtx, uri)
	if err != nil {
		return nil, fmt.Errorf("the MCP server %s couldn't read %s: %w", server, uri, err)
	}
	// Present the contents under the gateway URI, so the client can ask
	// for them again.
	rewritten := make([]mcp.ResourceContents, 0, len(contents))
	for _, content := range contents {
		switch typed := content.(type) {
		case mcp.TextResourceContents:
			typed.URI = request.Params.URI
			rewritten = append(rewritten, typed)
		case mcp.BlobResourceContents:
			typed.URI = request.Params.URI
			rewritten = append(rewritten, typed)
		default:
			rewritten = append(rewritten, content)
		}
	}
	return rewritten, nil
}

// invoke runs a tool on its server and records the call.
func (g *Gateway) invoke(ctx context.Context, r route, args any, meta *mcp.Meta) (*mcp.CallToolResult, error) {
	started := time.Now()
	if RemoteFromContext(ctx) && r.localOnly {
		why := "server " + r.server + " is only available on this computer"
		g.record(r, "denied", why, started, 0, 0, CallerFromContext(ctx))
		return nil, errors.New(why)
	}
	callCtx, cancel := context.WithTimeout(ctx, g.callTimeout)
	defer cancel()
	notify := g.relay(callCtx)
	result, err := r.upstream.call(callCtx, r.tool, args, meta, notify)
	status := "ok"
	errText := ""
	if err != nil {
		status = "error"
		errText = err.Error()
		if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) ||
			errors.Is(callCtx.Err(), context.DeadlineExceeded) {
			status = "timeout"
		}
	}
	var requestBytes, responseBytes int64
	if raw, err := json.Marshal(map[string]any{"name": r.tool, "arguments": args}); err == nil {
		requestBytes = int64(len(raw))
	}
	if result != nil {
		if raw, err := json.Marshal(result); err == nil {
			responseBytes = int64(len(raw))
		}
	}
	g.record(r, status, errText, started, requestBytes, responseBytes, CallerFromContext(ctx))
	if err != nil {
		// The client should know which server and tool failed, without
		// having to read the namespaced tool name.
		err = fmt.Errorf("the MCP server %s couldn't run %s: %w", r.server, r.tool, err)
	}
	return result, err
}

// relay passes on what a server says while a call runs: its progress and its
// log lines reach the client that asked for them.
func (g *Gateway) relay(ctx context.Context) func(mcp.JSONRPCNotification) {
	return func(notification mcp.JSONRPCNotification) {
		switch notification.Method {
		case "notifications/progress", "notifications/message":
		default:
			return
		}
		params := map[string]any{}
		for key, value := range notification.Params.AdditionalFields {
			params[key] = value
		}
		if len(notification.Params.Meta) > 0 {
			params["_meta"] = notification.Params.Meta
		}
		if notification.Method == "notifications/message" && !g.wantsLog(ctx, params) {
			return
		}
		g.mcp.SendNotificationToClient(ctx, notification.Method, params)
	}
}

// wantsLog says whether the client that made the call asked for a log line
// of this level. A client that never set a level gets the lines as before.
func (g *Gateway) wantsLog(ctx context.Context, params map[string]any) bool {
	session := server.ClientSessionFromContext(ctx)
	if session == nil {
		return false
	}
	g.mu.RLock()
	minimum, set := g.levels[session.SessionID()]
	g.mu.RUnlock()
	if !set {
		return true
	}
	level, _ := params["level"].(string)
	return mcp.LoggingLevel(level).ShouldSendTo(minimum)
}

func (g *Gateway) record(r route, status, errText string, started time.Time, requestBytes, responseBytes int64, caller string) {
	call := &store.Call{
		Profile:       g.profile,
		Caller:        caller,
		Server:        r.server,
		Tool:          r.tool,
		Method:        "tools/call",
		Status:        status,
		Error:         errText,
		LatencyMS:     time.Since(started).Milliseconds(),
		RequestBytes:  requestBytes,
		ResponseBytes: responseBytes,
	}
	if err := g.store.RecordCall(context.Background(), call); err != nil {
		log.Printf("record call: %v", err)
	}
}

// refreshLoop looks at the registry now and then, so a server that was
// added, edited or removed is served without a restart.
func (g *Gateway) refreshLoop() {
	if g.refresh <= 0 {
		return
	}
	ticker := time.NewTicker(g.refresh)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			g.sync(context.Background())
		case <-g.stop:
			return
		}
	}
}

// MCP returns the aggregated MCP server.
func (g *Gateway) MCP() *server.MCPServer { return g.mcp }

// Profile returns the profile name.
func (g *Gateway) Profile() string { return g.profile }

// Errors returns why servers failed to start, by name.
func (g *Gateway) Errors() map[string]string {
	g.mu.RLock()
	defer g.mu.RUnlock()
	out := make(map[string]string, len(g.errors))
	for k, v := range g.errors {
		out[k] = v
	}
	return out
}

// Status is what /healthz reports.
type Status struct {
	Profile    string            `json:"profile"`
	Version    string            `json:"version"`
	Servers    int               `json:"servers"`
	Running    int               `json:"running"`
	Tools      int               `json:"tools"`
	Prompts    int               `json:"prompts"`
	Resources  int               `json:"resources"`
	ToolSearch bool              `json:"toolSearch"`
	Errors     map[string]string `json:"errors,omitempty"`
	Endpoints  Endpoints         `json:"endpoints"`
}

// Endpoints are the profile's MCP URLs.
type Endpoints struct {
	Streamable string `json:"streamable"`
	SSE        string `json:"sse"`
}

// Status describes the gateway.
func (g *Gateway) Status() Status {
	g.mu.RLock()
	upstreams := make(map[string]*upstream, len(g.upstreams))
	for name, up := range g.upstreams {
		upstreams[name] = up
	}
	tools := len(g.routes)
	prompts := len(g.prompts)
	resources := len(g.resources) + len(g.templates)
	search := g.search
	g.mu.RUnlock()
	running := 0
	names := map[string]bool{}
	for name, up := range upstreams {
		names[name] = true
		up.mu.Lock()
		if up.client != nil {
			running++
		}
		up.mu.Unlock()
	}
	g.mu.RLock()
	for name := range g.errors {
		names[name] = true
	}
	g.mu.RUnlock()
	base := strings.TrimSuffix(g.baseURL, "/")
	return Status{
		Profile:    g.profile,
		Version:    Version,
		Servers:    len(names),
		Running:    running,
		Tools:      tools,
		Prompts:    prompts,
		Resources:  resources,
		ToolSearch: search,
		Errors:     g.Errors(),
		Endpoints: Endpoints{
			Streamable: base + "/mcp/" + g.profile,
			SSE:        base + "/mcp/" + g.profile + "/sse",
		},
	}
}

// Close ends every upstream of this profile and stops the loops. A server
// another profile has keeps running.
func (g *Gateway) Close() {
	g.closeOnce.Do(func() {
		close(g.stop)
		g.mu.Lock()
		g.closed = true
		g.mu.Unlock()
		// A sync that started just before the stop must finish before the
		// servers it holds are released.
		g.syncWg.Wait()
	})
	g.mu.Lock()
	servers := make([]*store.Server, 0, len(g.servers))
	for _, cfg := range g.servers {
		servers = append(servers, cfg)
	}
	g.servers = map[string]*store.Server{}
	g.upstreams = map[string]*upstream{}
	g.mu.Unlock()
	for _, cfg := range servers {
		g.pool.release(cfg)
	}
}

// Handler serves the profile over Streamable HTTP and SSE.
func (g *Gateway) Handler() http.Handler {
	mux := http.NewServeMux()
	streamable := server.NewStreamableHTTPServer(g.mcp,
		server.WithEndpointPath("/mcp/"+g.profile))
	sse := server.NewSSEServer(g.mcp,
		server.WithBaseURL(g.baseURL), server.WithBasePath("/mcp/"+g.profile))

	mux.Handle("/mcp/"+g.profile, streamable)
	mux.Handle("/mcp/"+g.profile+"/", streamable)
	mux.Handle(sse.CompleteSsePath(), sse)
	mux.Handle(sse.CompleteMessagePath(), sse)
	return mux
}

// reapIdle ends the connections nobody called for a while. A server that is
// needed again is started on the next call.
func (g *Gateway) reapIdle(now time.Time) {
	g.pool.reapIdle(now)
}
