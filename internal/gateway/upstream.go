package gateway

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/tk103331/mymcp/internal/oauth"
	"github.com/tk103331/mymcp/internal/secrets"
	"github.com/tk103331/mymcp/internal/store"
)

// relayGrace is how long a call's notification route is kept after it ends.
const relayGrace = 5 * time.Second

// upstream is one live MCP server behind the gateway. Every profile that has
// the same server shares one connection, so a command server runs once and
// not once per profile.
type upstream struct {
	mu           sync.Mutex
	cfg          *store.Server
	secrets      *secrets.Store
	client       client.MCPClient
	staleClient  client.MCPClient // ended when the calls still using it finish
	closing      bool
	info         mcp.Implementation
	capabilities mcp.ServerCapabilities
	instructions string
	tools        []mcp.Tool
	prompts      []mcp.Prompt
	resources    []mcp.Resource
	templates    []mcp.ResourceTemplate
	lastUsed     time.Time
	inFlight     int
	fingerprint  string
	refs         int

	// One notification handler is installed on the client. It gives each
	// notification to the call whose progress token it carries. An entry is
	// kept a little after the call, since a server may send its last
	// notification just as the call returns.
	relaysMu sync.Mutex
	relays   map[string]*relayEntry

	// A server may say its tools changed. List them again at once instead
	// of waiting for the periodic refresh.
	refreshMu   sync.Mutex
	lastRefresh time.Time

	// Several calls can be rejected at once. One token refresh is enough.
	tokenMu      sync.Mutex
	lastTokenTry time.Time
}

type relayEntry struct {
	fn func(mcp.JSONRPCNotification)
}

// Pool keeps one connection per MCP server for the whole gateway. The
// profiles share it, so a server is started once however many profiles have
// it.
type Pool struct {
	secrets *secrets.Store
	mu      sync.Mutex
	servers map[string]*upstream
	stop    chan struct{}
	once    sync.Once
}

// NewPool builds an empty pool.
func NewPool(secretStore *secrets.Store) *Pool {
	p := &Pool{
		secrets: secretStore,
		servers: map[string]*upstream{},
		stop:    make(chan struct{}),
	}
	go p.reapLoop()
	return p
}

// configFingerprint is what makes a server a different one: its settings.
// The timestamps are left out, so a server that was saved without a change
// keeps running.
func configFingerprint(cfg *store.Server) string {
	if cfg == nil {
		return ""
	}
	raw, _ := json.Marshal(struct {
		Transport     string
		Command       string
		Args          []string
		URL           string
		Env           map[string]string
		Headers       map[string]string
		OAuth         *store.OAuthConfig
		Executor      string
		Image         string
		Network       string
		Volumes       []string
		DisabledTools []string
		KeepAlive     bool
		IdleSeconds   int
	}{
		Transport: cfg.Transport, Command: cfg.Command, Args: cfg.Args, URL: cfg.URL,
		Env: cfg.Env, Headers: cfg.Headers, OAuth: cfg.OAuth, Executor: cfg.Executor,
		Image: cfg.Image, Network: cfg.Network, Volumes: cfg.Volumes,
		DisabledTools: cfg.DisabledTools, KeepAlive: cfg.KeepAlive, IdleSeconds: cfg.IdleSeconds,
	})
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}

// acquire returns the pool's connection to a server, starting it when it is
// not running yet. Every profile that has the server shares it.
func (p *Pool) acquire(cfg *store.Server) (*upstream, error) {
	p.mu.Lock()
	up, ok := p.servers[cfg.Name]
	if !ok {
		up = &upstream{
			cfg: cfg, secrets: p.secrets, fingerprint: configFingerprint(cfg),
			relays: map[string]*relayEntry{},
		}
		p.servers[cfg.Name] = up
	}
	up.refs++
	p.mu.Unlock()

	// The configuration check and the change are one step under the
	// upstream's lock, so only one of two profiles reconfigures it.
	fingerprint := configFingerprint(cfg)
	up.mu.Lock()
	changed := up.fingerprint != fingerprint
	if changed {
		up.cfg = cfg
		up.fingerprint = fingerprint
		up.tools = nil
		up.prompts = nil
		up.resources = nil
		up.templates = nil
		mcpClient := up.client
		up.client = nil
		up.mu.Unlock()
		closeClient(mcpClient)
	} else {
		up.mu.Unlock()
	}
	if err := up.connect(p.secrets); err != nil {
		return up, err
	}
	return up, nil
}

// release drops a profile's use of a server. The server stays in the pool as
// long as another profile has it.
func (p *Pool) release(cfg *store.Server) {
	p.mu.Lock()
	up, ok := p.servers[cfg.Name]
	if !ok {
		p.mu.Unlock()
		return
	}
	up.refs--
	if up.refs > 0 {
		p.mu.Unlock()
		return
	}
	delete(p.servers, cfg.Name)
	p.mu.Unlock()
	up.close()
}

// reapIdle ends the connections no one called for a while. A server that is
// needed again is started on the next call.
func (p *Pool) reapIdle(now time.Time) {
	p.mu.Lock()
	servers := make([]*upstream, 0, len(p.servers))
	for _, up := range p.servers {
		servers = append(servers, up)
	}
	p.mu.Unlock()
	for _, up := range servers {
		up.reapIdle(now)
	}
}

func (p *Pool) reapLoop() {
	ticker := time.NewTicker(reapEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			p.reapIdle(time.Now())
		case <-p.stop:
			return
		}
	}
}

// Close ends every connection.
func (p *Pool) Close() {
	p.once.Do(func() { close(p.stop) })
	p.mu.Lock()
	servers := make([]*upstream, 0, len(p.servers))
	for _, up := range p.servers {
		servers = append(servers, up)
	}
	p.servers = map[string]*upstream{}
	p.mu.Unlock()
	for _, up := range servers {
		up.close()
	}
}

// connect starts the server when it is not running and initializes it.
func (u *upstream) connect(secretStore *secrets.Store) error {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.secrets == nil {
		u.secrets = secretStore
	}
	return u.connectLocked()
}

func (u *upstream) connectLocked() error {
	if u.client != nil {
		return nil
	}
	cfg := u.cfg
	secretStore := u.secrets
	env, err := secretStore.ResolveMap(cfg.Env)
	if err != nil {
		return err
	}
	headers, err := secretStore.ResolveMap(cfg.Headers)
	if err != nil {
		return err
	}
	if cfg.OAuth != nil && cfg.Transport != "stdio" {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		token, err := oauth.AccessToken(ctx, cfg.OAuth, cfg.Name, secretStore, http.DefaultClient)
		cancel()
		if err != nil {
			return err
		}
		if headers == nil {
			headers = map[string]string{}
		}
		headers["Authorization"] = "Bearer " + token
	}
	var mcpClient client.MCPClient
	switch cfg.Transport {
	case "stdio":
		command, args := stdioCommand(cfg, env)
		mcpClient, err = client.NewStdioMCPClient(command, mergeEnv(os.Environ(), env), args...)
		if err != nil {
			return err
		}
	case "http":
		transportClient, err := transport.NewStreamableHTTP(cfg.URL, transport.WithHTTPHeaders(headers))
		if err != nil {
			return err
		}
		mcpClient = client.NewClient(transportClient)
	case "sse":
		transportClient, err := transport.NewSSE(cfg.URL, transport.WithHeaders(headers))
		if err != nil {
			return err
		}
		mcpClient = client.NewClient(transportClient)
	default:
		return fmt.Errorf("unknown transport %q", cfg.Transport)
	}
	starter, ok := mcpClient.(interface{ Start(context.Context) error })
	if !ok {
		mcpClient.Close()
		return fmt.Errorf("%s: client does not start", cfg.Name)
	}
	// One handler for the connection: it routes each notification to the
	// call that asked for it, instead of leaving one handler per call.
	mcpClient.OnNotification(u.handleNotification)
	// The SSE/HTTP stream lives as long as the client, not just this handshake.
	if err := starter.Start(context.Background()); err != nil {
		mcpClient.Close()
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	initRequest := mcp.InitializeRequest{}
	initRequest.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	initRequest.Params.ClientInfo = mcp.Implementation{Name: "mymcp", Version: Version}
	result, err := mcpClient.Initialize(ctx, initRequest)
	if err != nil {
		mcpClient.Close()
		return err
	}
	u.client, u.info, u.lastUsed = mcpClient, result.ServerInfo, time.Now()
	u.capabilities, u.instructions = result.Capabilities, result.Instructions
	return nil
}

// handleNotification gives a notification to the call it belongs to.
func (u *upstream) handleNotification(notification mcp.JSONRPCNotification) {
	switch notification.Method {
	case "notifications/tools/list_changed",
		"notifications/prompts/list_changed",
		"notifications/resources/list_changed":
		go u.refreshTools()
		return
	}
	token := ""
	if value, ok := notification.Params.AdditionalFields["progressToken"]; ok {
		token = fmt.Sprint(value)
	}
	u.relaysMu.Lock()
	defer u.relaysMu.Unlock()
	if token != "" {
		if entry := u.relays[token]; entry != nil {
			entry.fn(notification)
		}
		return
	}
	// A log line with no token belongs to every call in progress.
	for _, entry := range u.relays {
		entry.fn(notification)
	}
}

// refreshTools lists the tools again when the server says they changed. The
// gateway's next registry check picks up the new surface from the tools.
func (u *upstream) refreshTools() {
	u.refreshMu.Lock()
	if time.Since(u.lastRefresh) < 2*time.Second {
		u.refreshMu.Unlock()
		return
	}
	u.lastRefresh = time.Now()
	u.refreshMu.Unlock()
	if err := u.discover(); err != nil {
		log.Printf("server %s serving list changed: %v", u.cfg.Name, err)
	}
}

// discover lists the server's tools, and its prompts and resources when it
// says it has them. Prompts and resources failing to list are not fatal:
// the tools it serves are unaffected.
func (u *upstream) discover() error {
	u.mu.Lock()
	mcpClient := u.client
	capabilities := u.capabilities
	u.mu.Unlock()
	if mcpClient == nil {
		return fmt.Errorf("%s: not connected", u.cfg.Name)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	list, err := mcpClient.ListTools(ctx, mcp.ListToolsRequest{})
	if err != nil {
		return err
	}
	var prompts []mcp.Prompt
	if capabilities.Prompts != nil {
		if result, err := mcpClient.ListPrompts(ctx, mcp.ListPromptsRequest{}); err != nil {
			log.Printf("server %s prompts: %v", u.cfg.Name, err)
		} else {
			prompts = result.Prompts
		}
	}
	var resources []mcp.Resource
	var templates []mcp.ResourceTemplate
	if capabilities.Resources != nil {
		if result, err := mcpClient.ListResources(ctx, mcp.ListResourcesRequest{}); err != nil {
			log.Printf("server %s resources: %v", u.cfg.Name, err)
		} else {
			resources = result.Resources
		}
		if result, err := mcpClient.ListResourceTemplates(ctx, mcp.ListResourceTemplatesRequest{}); err != nil {
			log.Printf("server %s resource templates: %v", u.cfg.Name, err)
		} else {
			templates = result.ResourceTemplates
		}
	}
	u.mu.Lock()
	u.tools = list.Tools
	u.prompts = prompts
	u.resources = resources
	u.templates = templates
	u.mu.Unlock()
	return nil
}

// about is what the server says of itself: what it is for.
func (u *upstream) about() string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return firstClause(u.instructions)
}

// toolList are the server's tools.
func (u *upstream) toolList() []mcp.Tool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]mcp.Tool(nil), u.tools...)
}

// toolNamed is one of the server's tools.
func (u *upstream) toolNamed(name string) (mcp.Tool, bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, tool := range u.tools {
		if tool.Name == name {
			return tool, true
		}
	}
	return mcp.Tool{}, false
}

// promptList is what the server offers as prompts, if it offers any.
func (u *upstream) promptList() []mcp.Prompt {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]mcp.Prompt(nil), u.prompts...)
}

// resourceList is what the server offers as resources, if it offers any.
func (u *upstream) resourceList() []mcp.Resource {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]mcp.Resource(nil), u.resources...)
}

// templateList is what the server offers as resource templates.
func (u *upstream) templateList() []mcp.ResourceTemplate {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]mcp.ResourceTemplate(nil), u.templates...)
}

// getPrompt fetches one prompt from the server.
func (u *upstream) getPrompt(ctx context.Context, name string, arguments map[string]string) (*mcp.GetPromptResult, error) {
	u.mu.Lock()
	mcpClient := u.client
	u.mu.Unlock()
	if mcpClient == nil {
		return nil, fmt.Errorf("%s: not connected", u.cfg.Name)
	}
	request := mcp.GetPromptRequest{}
	request.Params.Name = name
	request.Params.Arguments = arguments
	return mcpClient.GetPrompt(ctx, request)
}

// readResource reads one resource from the server.
func (u *upstream) readResource(ctx context.Context, uri string) ([]mcp.ResourceContents, error) {
	u.mu.Lock()
	mcpClient := u.client
	u.mu.Unlock()
	if mcpClient == nil {
		return nil, fmt.Errorf("%s: not connected", u.cfg.Name)
	}
	request := mcp.ReadResourceRequest{}
	request.Params.URI = uri
	result, err := mcpClient.ReadResource(ctx, request)
	if err != nil {
		return nil, err
	}
	return result.Contents, nil
}

// close ends the connection. A connection with calls in flight is ended when
// the last of them finishes.
func (u *upstream) close() {
	u.mu.Lock()
	mcpClient := u.client
	u.client = nil
	if u.inFlight > 0 {
		if u.staleClient != nil && u.staleClient != mcpClient {
			old := u.staleClient
			u.staleClient = mcpClient
			u.mu.Unlock()
			closeClient(old)
			return
		}
		u.staleClient = mcpClient
		u.closing = true
		u.mu.Unlock()
		return
	}
	u.mu.Unlock()
	closeClient(mcpClient)
}

func closeClient(mcpClient client.MCPClient) {
	if mcpClient != nil {
		if err := mcpClient.Close(); err != nil {
			log.Printf("close upstream: %v", err)
		}
	}
}

// reapIdle ends a connection nobody called for a while.
func (u *upstream) reapIdle(now time.Time) {
	u.mu.Lock()
	idle := time.Duration(u.cfg.IdleSeconds) * time.Second
	if idle <= 0 {
		idle = 10 * time.Minute
	}
	if u.cfg.KeepAlive || u.client == nil || u.inFlight > 0 || u.lastUsed.IsZero() || now.Sub(u.lastUsed) <= idle {
		u.mu.Unlock()
		return
	}
	mcpClient := u.client
	u.client = nil
	u.mu.Unlock()
	closeClient(mcpClient)
}

// secretStore is the vault of this server.
func (u *upstream) secretStore() *secrets.Store {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.secrets
}

// call runs a tool on the server. A server that died is started again and
// the call is tried once more.
func (u *upstream) call(ctx context.Context, tool string, args any, meta *mcp.Meta, relay func(mcp.JSONRPCNotification)) (*mcp.CallToolResult, error) {
	u.mu.Lock()
	u.inFlight++
	u.lastUsed = time.Now()
	u.mu.Unlock()
	defer func() {
		u.mu.Lock()
		u.inFlight--
		if u.inFlight == 0 && u.closing {
			stale := u.staleClient
			u.staleClient = nil
			u.closing = false
			u.mu.Unlock()
			closeClient(stale)
			return
		}
		u.mu.Unlock()
	}()

	// The upstream's one handler finds this call by the progress token.
	key := ""
	if meta != nil && meta.ProgressToken != nil {
		key = fmt.Sprint(meta.ProgressToken)
	}
	if key != "" && relay != nil {
		entry := &relayEntry{fn: relay}
		u.relaysMu.Lock()
		u.relays[key] = entry
		u.relaysMu.Unlock()
		// A server may send its last notification just as the call
		// returns, so keep the entry briefly. A later call with the same
		// token replaces it, and is not removed by this timer.
		defer time.AfterFunc(relayGrace, func() {
			u.relaysMu.Lock()
			if u.relays[key] == entry {
				delete(u.relays, key)
			}
			u.relaysMu.Unlock()
		})
	}

	request := mcp.CallToolRequest{}
	request.Params.Name = tool
	request.Params.Arguments = args
	request.Params.Meta = meta

	result, err := u.callOnce(ctx, request)
	if err != nil && isDead(err) {
		// The server died: start it again and try the call once more.
		u.close()
		if connectErr := u.connect(u.secretStore()); connectErr == nil {
			result, err = u.callOnce(ctx, request)
		}
	} else if err != nil && isUnauthorized(err) && u.cfg.OAuth != nil {
		// The server rejected the token: renew it and open a new
		// connection with the new Authorization header.
		if refreshErr := u.renewToken(); refreshErr != nil {
			err = fmt.Errorf("%w (token refresh failed: %v)", err, refreshErr)
		} else {
			u.close()
			if connectErr := u.connect(u.secretStore()); connectErr == nil {
				result, err = u.callOnce(ctx, request)
			}
		}
	}
	return result, err
}

// renewToken asks for a fresh access token. Concurrent calls share one try.
func (u *upstream) renewToken() error {
	u.tokenMu.Lock()
	defer u.tokenMu.Unlock()
	if time.Since(u.lastTokenTry) < 2*time.Second {
		return nil // another call just renewed it
	}
	u.lastTokenTry = time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := oauth.Refresh(ctx, u.cfg.OAuth, u.cfg.Name, u.secretStore(), http.DefaultClient)
	return err
}

// callOnce sends the call to the server.
func (u *upstream) callOnce(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
	u.mu.Lock()
	mcpClient := u.client
	u.mu.Unlock()
	if mcpClient == nil {
		return nil, fmt.Errorf("%s: not connected", u.cfg.Name)
	}
	return mcpClient.CallTool(ctx, request)
}

// isUnauthorized says whether the server rejected the access token.
func isUnauthorized(err error) bool {
	if err == nil {
		return false
	}
	var rejected *transport.OAuthAuthorizationRequiredError
	if errors.As(err, &rejected) {
		return true
	}
	text := strings.ToLower(err.Error())
	return strings.Contains(text, "status 401") || strings.Contains(text, "code: 401") ||
		strings.Contains(text, "unauthorized")
}

// isDead says whether an error means the server is gone rather than that the
// call itself failed.
func isDead(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) || errors.Is(err, os.ErrProcessDone) {
		return true
	}
	text := strings.ToLower(err.Error())
	for _, needle := range []string{
		"closed pipe", "broken pipe", "connection reset", "connection refused",
		"transport closed", "session closed", "server closed", "eof",
		"not connected", "use of closed", "process already finished",
	} {
		if strings.Contains(text, needle) {
			return true
		}
	}
	return false
}

// stdioCommand is the local command or its docker sandbox wrapper.
func stdioCommand(cfg *store.Server, env map[string]string) (string, []string) {
	if cfg.Executor != "docker" {
		return cfg.Command, cfg.Args
	}
	args := []string{"run", "--rm", "-i", "--init"}
	network := cfg.Network
	if network == "" {
		network = "bridge"
	}
	args = append(args, "--network", network)
	for _, volume := range cfg.Volumes {
		args = append(args, "--volume", volume)
	}
	keys := make([]string, 0, len(env))
	for key := range env {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		args = append(args, "--env", key)
	}
	args = append(args, cfg.Image)
	if cfg.Command != "" {
		args = append(args, cfg.Command)
		args = append(args, cfg.Args...)
	}
	return "docker", args
}

func mergeEnv(base []string, extra map[string]string) []string {
	if len(extra) == 0 {
		return base
	}
	values := make(map[string]string, len(base)+len(extra))
	order := make([]string, 0, len(base)+len(extra))
	for _, entry := range base {
		key, value, ok := strings.Cut(entry, "=")
		if !ok {
			continue
		}
		if _, exists := values[key]; !exists {
			order = append(order, key)
		}
		values[key] = value
	}
	for key, value := range extra {
		if _, exists := values[key]; !exists {
			order = append(order, key)
		}
		values[key] = value
	}
	out := make([]string, 0, len(order))
	for _, key := range order {
		out = append(out, key+"="+values[key])
	}
	return out
}
