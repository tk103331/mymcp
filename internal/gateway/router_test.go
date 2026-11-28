package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/client"
	"github.com/mark3labs/mcp-go/client/transport"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/tk103331/mymcp/internal/oauth"
	"github.com/tk103331/mymcp/internal/secrets"
	"github.com/tk103331/mymcp/internal/store"
)

// upstreamServer starts an MCP server with the given tools and returns its
// base URL.
func upstreamServer(t *testing.T, tools map[string]string) string {
	t.Helper()
	upstream := server.NewMCPServer("demo", "1.0.0")
	for name, description := range tools {
		upstream.AddTool(mcp.NewTool(name,
			mcp.WithDescription(description),
			mcp.WithString("text", mcp.Required()),
		), func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			args, _ := request.Params.Arguments.(map[string]any)
			text, _ := args["text"].(string)
			return mcp.NewToolResultText(request.Params.Name + ":" + text), nil
		})
	}
	return serveUpstream(t, upstream)
}

// fullServer starts an MCP server with a tool, a prompt, a resource and a
// resource template, and returns its base URL and the server itself.
func fullServer(t *testing.T) (string, *server.MCPServer) {
	t.Helper()
	upstream := server.NewMCPServer("demo", "1.0.0",
		server.WithToolCapabilities(true),
		server.WithPromptCapabilities(true),
		server.WithResourceCapabilities(false, true),
	)
	upstream.AddTool(mcp.NewTool("echo", mcp.WithDescription("Echo text back")),
		func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			return mcp.NewToolResultText("echo"), nil
		})
	upstream.AddPrompt(mcp.NewPrompt("greet",
		mcp.WithPromptDescription("Greet someone"),
		mcp.WithArgument("name", mcp.ArgumentDescription("Who to greet"), mcp.RequiredArgument()),
	), func(ctx context.Context, request mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
		name := request.Params.Arguments["name"]
		return &mcp.GetPromptResult{
			Description: "A greeting",
			Messages: []mcp.PromptMessage{
				mcp.NewPromptMessage(mcp.RoleUser, mcp.NewTextContent("Hello, "+name+"!")),
			},
		}, nil
	})
	upstream.AddResource(mcp.NewResource("memo://notes/1", "First note",
		mcp.WithResourceDescription("A note"), mcp.WithMIMEType("text/plain")),
		func(ctx context.Context, request mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
			return []mcp.ResourceContents{mcp.TextResourceContents{
				URI: "memo://notes/1", MIMEType: "text/plain", Text: "hello notes",
			}}, nil
		})
	upstream.AddResourceTemplate(mcp.NewResourceTemplate("memo://notes/{id}", "Note by id",
		mcp.WithTemplateDescription("Any note")),
		func(ctx context.Context, request mcp.ReadResourceRequest) ([]mcp.ResourceContents, error) {
			return []mcp.ResourceContents{mcp.TextResourceContents{
				URI: request.Params.URI, MIMEType: "text/plain", Text: "note body",
			}}, nil
		})
	return serveUpstream(t, upstream), upstream
}

// serveUpstream serves an MCP server over SSE and returns its base URL.
func serveUpstream(t *testing.T, upstream *server.MCPServer) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	base := "http://" + listener.Addr().String()
	sse := server.NewSSEServer(upstream, server.WithBaseURL(base))
	httpServer := httptest.NewUnstartedServer(sse)
	httpServer.Listener = listener
	httpServer.Start()
	t.Cleanup(httpServer.Close)
	return base
}

// testStore opens a store with the default profile.
func testStore(t *testing.T) (*store.DB, *secrets.Store) {
	t.Helper()
	dir := t.TempDir()
	db, err := store.Open(filepath.Join(dir, "mymcp.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	secretStore, err := secrets.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.EnsureDefaultProfile(context.Background()); err != nil {
		t.Fatal(err)
	}
	return db, secretStore
}

func TestRouterSaysWhatItServes(t *testing.T) {
	base := upstreamServer(t, map[string]string{"echo": "Echo text back"})
	db, secretStore := testStore(t)
	ctx := context.Background()
	if _, err := db.UpsertServer(ctx, &store.Server{
		Name: "demo", Transport: "sse", URL: base + "/sse", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.AttachServer(ctx, "default", "demo", true); err != nil {
		t.Fatal(err)
	}
	g, err := New(Options{Profile: "default", Store: db, Secrets: secretStore, BaseURL: "http://gateway"})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()

	gatewayHTTP := httptest.NewServer(g.Handler())
	defer gatewayHTTP.Close()
	mcpClient := connect(t, gatewayHTTP.URL+"/mcp/default")
	result, err := mcpClient.Initialize(ctx, initializeRequest())
	if err != nil {
		t.Fatal(err)
	}
	instructions := result.Instructions
	if !strings.Contains(instructions, "demo") {
		t.Fatalf("instructions = %q", instructions)
	}
	if !strings.Contains(instructions, "echo") {
		t.Fatalf("instructions = %q", instructions)
	}
	if !strings.Contains(instructions, "Tools of default") {
		t.Fatalf("instructions = %q", instructions)
	}
}

func TestRouterServesPromptsAndResources(t *testing.T) {
	base, _ := fullServer(t)
	db, secretStore := testStore(t)
	ctx := context.Background()
	if _, err := db.UpsertServer(ctx, &store.Server{
		Name: "demo", Transport: "sse", URL: base + "/sse", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.AttachServer(ctx, "default", "demo", true); err != nil {
		t.Fatal(err)
	}
	g, err := New(Options{Profile: "default", Store: db, Secrets: secretStore, BaseURL: "http://gateway",
		RefreshInterval: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()

	gatewayHTTP := httptest.NewServer(g.Handler())
	defer gatewayHTTP.Close()
	mcpClient := connect(t, gatewayHTTP.URL+"/mcp/default")
	result, err := mcpClient.Initialize(ctx, initializeRequest())
	if err != nil {
		t.Fatal(err)
	}
	if result.Capabilities.Prompts == nil || result.Capabilities.Resources == nil {
		t.Fatalf("capabilities = %+v", result.Capabilities)
	}

	// The server's prompt is there under the gateway's name, and asking
	// for it runs it upstream.
	prompts, err := mcpClient.ListPrompts(ctx, mcp.ListPromptsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(prompts.Prompts) != 1 || prompts.Prompts[0].Name != "demo__greet" {
		t.Fatalf("prompts = %+v", prompts.Prompts)
	}
	getPrompt := mcp.GetPromptRequest{}
	getPrompt.Params.Name = "demo__greet"
	getPrompt.Params.Arguments = map[string]string{"name": "World"}
	prompt, err := mcpClient.GetPrompt(ctx, getPrompt)
	if err != nil {
		t.Fatal(err)
	}
	if len(prompt.Messages) != 1 {
		t.Fatalf("prompt messages = %+v", prompt.Messages)
	}
	if text, ok := prompt.Messages[0].Content.(mcp.TextContent); !ok || text.Text != "Hello, World!" {
		t.Fatalf("prompt content = %+v", prompt.Messages[0].Content)
	}

	// Resources are listed and read behind the gateway's URI.
	resources, err := mcpClient.ListResources(ctx, mcp.ListResourcesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(resources.Resources) != 1 || resources.Resources[0].URI != "mymcp://demo/memo://notes/1" {
		t.Fatalf("resources = %+v", resources.Resources)
	}
	read := mcp.ReadResourceRequest{}
	read.Params.URI = "mymcp://demo/memo://notes/1"
	contents, err := mcpClient.ReadResource(ctx, read)
	if err != nil {
		t.Fatal(err)
	}
	if len(contents.Contents) != 1 {
		t.Fatalf("contents = %+v", contents.Contents)
	}
	if note, ok := contents.Contents[0].(mcp.TextResourceContents); !ok ||
		note.Text != "hello notes" || note.URI != "mymcp://demo/memo://notes/1" {
		t.Fatalf("note = %+v", contents.Contents[0])
	}

	// Templates are listed namespaced, and a URI filled from one reads
	// through the gateway.
	templates, err := mcpClient.ListResourceTemplates(ctx, mcp.ListResourceTemplatesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(templates.ResourceTemplates) != 1 ||
		templates.ResourceTemplates[0].URITemplate.Raw() != "mymcp://demo/memo://notes/{id}" {
		t.Fatalf("templates = %+v", templates.ResourceTemplates)
	}
	read.Params.URI = "mymcp://demo/memo://notes/42"
	contents, err = mcpClient.ReadResource(ctx, read)
	if err != nil {
		t.Fatal(err)
	}
	if note, ok := contents.Contents[0].(mcp.TextResourceContents); !ok || note.Text != "note body" {
		t.Fatalf("template note = %+v", contents.Contents[0])
	}
}

func TestRouterHidesLocalOnlyPromptsAndResourcesFromRemoteCallers(t *testing.T) {
	base, _ := fullServer(t)
	db, secretStore := testStore(t)
	ctx := context.Background()
	if _, err := db.UpsertServer(ctx, &store.Server{
		Name: "demo", Transport: "sse", URL: base + "/sse", Enabled: true, LocalOnly: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.AttachServer(ctx, "default", "demo", true); err != nil {
		t.Fatal(err)
	}
	g, err := New(Options{Profile: "default", Store: db, Secrets: secretStore, BaseURL: "http://gateway",
		RefreshInterval: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()

	inner := g.Handler()
	// Pretend every request comes from another computer.
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inner.ServeHTTP(w, r.WithContext(WithRemote(r.Context(), true)))
	}))
	defer remote.Close()
	mcpClient := connect(t, remote.URL+"/mcp/default")
	if _, err := mcpClient.Initialize(ctx, initializeRequest()); err != nil {
		t.Fatal(err)
	}
	prompts, err := mcpClient.ListPrompts(ctx, mcp.ListPromptsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(prompts.Prompts) != 0 {
		t.Fatalf("remote prompts = %+v", prompts.Prompts)
	}
	resources, err := mcpClient.ListResources(ctx, mcp.ListResourcesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(resources.Resources) != 0 {
		t.Fatalf("remote resources = %+v", resources.Resources)
	}
	templates, err := mcpClient.ListResourceTemplates(ctx, mcp.ListResourceTemplatesRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(templates.ResourceTemplates) != 0 {
		t.Fatalf("remote templates = %+v", templates.ResourceTemplates)
	}
	// Knowing the name anyway does not help a remote caller.
	getPrompt := mcp.GetPromptRequest{}
	getPrompt.Params.Name = "demo__greet"
	if _, err := mcpClient.GetPrompt(ctx, getPrompt); err == nil {
		t.Fatal("a remote caller got a local-only prompt")
	}
	read := mcp.ReadResourceRequest{}
	read.Params.URI = "mymcp://demo/memo://notes/1"
	if _, err := mcpClient.ReadResource(ctx, read); err == nil {
		t.Fatal("a remote caller read a local-only resource")
	}
}

// TestRouterServesPromptsAddedLater checks that a prompt the upstream gains
// while the gateway is running reaches the clients without a restart, both
// through the upstream's notification and the periodic registry check.
func TestRouterServesPromptsAddedLater(t *testing.T) {
	base, remote := fullServer(t)
	db, secretStore := testStore(t)
	ctx := context.Background()
	if _, err := db.UpsertServer(ctx, &store.Server{
		Name: "demo", Transport: "sse", URL: base + "/sse", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.AttachServer(ctx, "default", "demo", true); err != nil {
		t.Fatal(err)
	}
	g, err := New(Options{Profile: "default", Store: db, Secrets: secretStore, BaseURL: "http://gateway",
		RefreshInterval: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()

	gatewayHTTP := httptest.NewServer(g.Handler())
	defer gatewayHTTP.Close()
	mcpClient := connect(t, gatewayHTTP.URL+"/mcp/default", transport.WithContinuousListening())
	changed := make(chan bool, 4)
	mcpClient.OnNotification(func(notification mcp.JSONRPCNotification) {
		if notification.Method == "notifications/prompts/list_changed" {
			changed <- true
		}
	})
	prompts, err := mcpClient.ListPrompts(ctx, mcp.ListPromptsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(prompts.Prompts) != 1 {
		t.Fatalf("prompts = %+v", prompts.Prompts)
	}

	remote.AddPrompt(mcp.NewPrompt("later", mcp.WithPromptDescription("Added later")),
		func(ctx context.Context, request mcp.GetPromptRequest) (*mcp.GetPromptResult, error) {
			return &mcp.GetPromptResult{Messages: []mcp.PromptMessage{
				mcp.NewPromptMessage(mcp.RoleUser, mcp.NewTextContent("later")),
			}}, nil
		})
	// The notification wakes the gateway, and the following sync rebuilds
	// its tables.
	var listed []mcp.Prompt
	for i := 0; i < 100; i++ {
		g.sync(ctx)
		list, err := mcpClient.ListPrompts(ctx, mcp.ListPromptsRequest{})
		if err != nil {
			t.Fatal(err)
		}
		listed = list.Prompts
		if len(listed) == 2 {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if len(listed) != 2 {
		t.Fatalf("prompts after change = %+v", listed)
	}
	names := map[string]bool{}
	for _, prompt := range listed {
		names[prompt.Name] = true
	}
	if !names["demo__greet"] || !names["demo__later"] {
		t.Fatalf("prompt names = %+v", listed)
	}
	select {
	case <-changed:
	case <-time.After(5 * time.Second):
		t.Fatal("the client was not told its prompts changed")
	}
	// Close the client first: its listening stream keeps the server's
	// connection open.
	mcpClient.Close()
}

func TestRouterServesNewServersWithoutRestart(t *testing.T) {
	base := upstreamServer(t, map[string]string{"echo": "Echo text back"})
	db, secretStore := testStore(t)
	ctx := context.Background()
	if _, err := db.UpsertServer(ctx, &store.Server{
		Name: "demo", Transport: "sse", URL: base + "/sse", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.AttachServer(ctx, "default", "demo", true); err != nil {
		t.Fatal(err)
	}
	g, err := New(Options{Profile: "default", Store: db, Secrets: secretStore, BaseURL: "http://gateway",
		RefreshInterval: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()

	gatewayHTTP := httptest.NewServer(g.Handler())
	defer gatewayHTTP.Close()
	mcpClient := connect(t, gatewayHTTP.URL+"/mcp/default", transport.WithContinuousListening())
	changed := make(chan bool, 4)
	mcpClient.OnNotification(func(notification mcp.JSONRPCNotification) {
		if notification.Method == "notifications/tools/list_changed" {
			changed <- true
		}
	})
	tools, err := mcpClient.ListTools(ctx, mcp.ListToolsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(tools.Tools) != 1 || tools.Tools[0].Name != "demo__echo" {
		t.Fatalf("tools = %+v", tools.Tools)
	}

	// A second server joins the profile: the gateway serves it without a
	// restart.
	other := upstreamServer(t, map[string]string{"greet": "Say hello"})
	if _, err := db.UpsertServer(ctx, &store.Server{
		Name: "other", Transport: "sse", URL: other + "/sse", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.AttachServer(ctx, "default", "other", true); err != nil {
		t.Fatal(err)
	}
	g.sync(ctx)
	tools, err = mcpClient.ListTools(ctx, mcp.ListToolsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(tools.Tools) != 2 {
		t.Fatalf("tools after refresh = %+v", tools.Tools)
	}
	select {
	case <-changed:
	case <-time.After(5 * time.Second):
		t.Fatal("the client was not told its tools changed")
	}
	// A server that leaves the profile is served no more.
	if err := db.DetachServer(ctx, "default", "other"); err != nil {
		t.Fatal(err)
	}
	g.sync(ctx)
	tools, err = mcpClient.ListTools(ctx, mcp.ListToolsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(tools.Tools) != 1 || tools.Tools[0].Name != "demo__echo" {
		t.Fatalf("tools after detach = %+v", tools.Tools)
	}
	// Close the client first: its listening stream keeps the server's
	// connection open.
	mcpClient.Close()
}

func TestRouterSharesOneServerBetweenProfiles(t *testing.T) {
	base := upstreamServer(t, map[string]string{"echo": "Echo text back"})
	db, secretStore := testStore(t)
	ctx := context.Background()
	if _, err := db.UpsertServer(ctx, &store.Server{
		Name: "demo", Transport: "sse", URL: base + "/sse", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	for _, profile := range []string{"default", "work"} {
		if profile != "default" {
			if _, err := db.UpsertProfile(ctx, &store.Profile{Name: profile}); err != nil {
				t.Fatal(err)
			}
		}
		if err := db.AttachServer(ctx, profile, "demo", true); err != nil {
			t.Fatal(err)
		}
	}
	manager, err := NewManager(ctx, db, secretStore, ManagerOptions{BaseURL: "http://gateway"})
	if err != nil {
		t.Fatal(err)
	}
	defer manager.Close()

	first := manager.gateways["default"].routes["demo__echo"].upstream
	second := manager.gateways["work"].routes["demo__echo"].upstream
	if first == nil || second == nil {
		t.Fatal("the server is not routed in both profiles")
	}
	if first != second {
		t.Fatal("the profiles did not share one connection")
	}
	manager.pool.mu.Lock()
	servers := len(manager.pool.servers)
	manager.pool.mu.Unlock()
	if servers != 1 {
		t.Fatalf("pool holds %d servers", servers)
	}
}

func TestRouterCallsToolByAnyName(t *testing.T) {
	base := upstreamServer(t, map[string]string{"echo": "Echo text back"})
	db, secretStore := testStore(t)
	ctx := context.Background()
	if _, err := db.UpsertServer(ctx, &store.Server{
		Name: "demo", Transport: "sse", URL: base + "/sse", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.AttachServer(ctx, "default", "demo", true); err != nil {
		t.Fatal(err)
	}
	g, err := New(Options{Profile: "default", Store: db, Secrets: secretStore, BaseURL: "http://gateway"})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()

	for _, name := range []string{"demo__echo", "echo", "mcp__mymcp__demo__echo"} {
		result, err := g.CallTool(ctx, name, map[string]any{"text": "hi"})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		content, ok := result.Content[0].(mcp.TextContent)
		if !ok || content.Text != "echo:hi" {
			t.Fatalf("%s: content = %+v", name, result.Content[0])
		}
	}
	if _, err := g.CallTool(ctx, "nothing", nil); err == nil {
		t.Fatal("a tool that does not exist was called")
	}
}

func TestRouterCallTimeout(t *testing.T) {
	upstream := server.NewMCPServer("slow", "1.0.0")
	upstream.AddTool(mcp.NewTool("wait", mcp.WithDescription("Wait a while")),
		func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(5 * time.Second):
				return mcp.NewToolResultText("late"), nil
			}
		})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	base := "http://" + listener.Addr().String()
	sse := server.NewSSEServer(upstream, server.WithBaseURL(base))
	httpServer := httptest.NewUnstartedServer(sse)
	httpServer.Listener = listener
	httpServer.Start()
	defer httpServer.Close()

	db, secretStore := testStore(t)
	ctx := context.Background()
	if _, err := db.UpsertServer(ctx, &store.Server{
		Name: "slow", Transport: "sse", URL: base + "/sse", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.AttachServer(ctx, "default", "slow", true); err != nil {
		t.Fatal(err)
	}
	g, err := New(Options{Profile: "default", Store: db, Secrets: secretStore, BaseURL: "http://gateway",
		CallTimeout: 200 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()

	if _, err := g.CallTool(ctx, "slow__wait", map[string]any{}); err == nil {
		t.Fatal("the call did not time out")
	}
	calls, err := db.RecentCalls(ctx, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) == 0 || calls[0].Status != "timeout" {
		t.Fatalf("calls = %+v", calls)
	}
}

func TestFindToolsMatchesWhatIsWanted(t *testing.T) {
	tools := []toolView{
		{name: "github__create_issue", server: "github", tool: "create_issue",
			description: "Create a new issue in a repository"},
		{name: "github__list_issues", server: "github", tool: "list_issues",
			description: "List the issues of a repository"},
		{name: "files__read", server: "files", tool: "read",
			description: "Read a file from disk"},
	}
	matches := matchTools(tools, "create an issue")
	if len(matches) != 1 || matches[0].name != "github__create_issue" {
		t.Fatalf("matches = %+v", matches)
	}
	// Words of a description alone are not what was asked for.
	if matches := matchTools(tools, "the repository of a thing"); len(matches) != 0 {
		t.Fatalf("matches = %+v", matches)
	}
	// The name of the tool is the query.
	if matches := matchTools(tools, "read"); len(matches) != 1 || matches[0].name != "files__read" {
		t.Fatalf("matches = %+v", matches)
	}
	// A Chinese query finds the tool whose description says so.
	chinese := []toolView{
		{name: "shot__screenshot", server: "shot", tool: "screenshot",
			description: "截屏，屏幕截图"},
	}
	if matches := matchTools(chinese, "截屏"); len(matches) != 1 {
		t.Fatalf("matches = %+v", matches)
	}
	// A tool that is written in English is not found by a Chinese query.
	english := []toolView{
		{name: "shot__screenshot", server: "shot", tool: "screenshot",
			description: "Take a screenshot of the screen"},
	}
	if matches := matchTools(english, "截屏"); len(matches) != 0 {
		t.Fatalf("matches = %+v", matches)
	}
}

func TestFindToolsSaysWhatThereIs(t *testing.T) {
	base := upstreamServer(t, map[string]string{"echo": "Echo text back", "greet": "Say hello"})
	db, secretStore := testStore(t)
	ctx := context.Background()
	if _, err := db.UpsertServer(ctx, &store.Server{
		Name: "demo", Transport: "sse", URL: base + "/sse", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.AttachServer(ctx, "default", "demo", true); err != nil {
		t.Fatal(err)
	}
	g, err := New(Options{Profile: "default", Store: db, Secrets: secretStore, BaseURL: "http://gateway",
		ToolSearch: true, ToolSearchThreshold: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()

	gatewayHTTP := httptest.NewServer(g.Handler())
	defer gatewayHTTP.Close()
	mcpClient := connect(t, gatewayHTTP.URL+"/mcp/default")
	tools, err := mcpClient.ListTools(ctx, mcp.ListToolsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(tools.Tools) != 2 {
		t.Fatalf("search surface = %+v", tools.Tools)
	}
	// The description of find_tools names the servers behind it.
	if !strings.Contains(tools.Tools[0].Description, "demo") {
		t.Fatalf("find description = %q", tools.Tools[0].Description)
	}

	find := mcp.CallToolRequest{}
	find.Params.Name = findToolName
	find.Params.Arguments = map[string]any{"query": "echo"}
	found, err := mcpClient.CallTool(ctx, find)
	if err != nil {
		t.Fatal(err)
	}
	text, ok := found.Content[0].(mcp.TextContent)
	if !ok || !strings.Contains(text.Text, "demo__echo") {
		t.Fatalf("find result = %+v", found.Content[0])
	}

	// A query nothing matches says what there is.
	find.Params.Arguments = map[string]any{"query": "zzzqqq"}
	found, err = mcpClient.CallTool(ctx, find)
	if err != nil {
		t.Fatal(err)
	}
	text, ok = found.Content[0].(mcp.TextContent)
	if !ok || !strings.Contains(text.Text, "No tool was found") || !strings.Contains(text.Text, "demo") {
		t.Fatalf("find result = %+v", found.Content[0])
	}
}

func TestRouterRelaysProgress(t *testing.T) {
	upstream := server.NewMCPServer("work", "1.0.0")
	upstream.AddTool(mcp.NewTool("go", mcp.WithDescription("Work a little")),
		func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			var token any
			if request.Params.Meta != nil {
				token = request.Params.Meta.ProgressToken
			}
			upstream.SendNotificationToClient(ctx, "notifications/progress", map[string]any{
				"progressToken": token, "progress": 1, "total": 2, "message": "half way",
			})
			return mcp.NewToolResultText("done"), nil
		})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	base := "http://" + listener.Addr().String()
	sse := server.NewSSEServer(upstream, server.WithBaseURL(base))
	httpServer := httptest.NewUnstartedServer(sse)
	httpServer.Listener = listener
	httpServer.Start()
	defer httpServer.Close()

	db, secretStore := testStore(t)
	ctx := context.Background()
	if _, err := db.UpsertServer(ctx, &store.Server{
		Name: "work", Transport: "sse", URL: base + "/sse", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.AttachServer(ctx, "default", "work", true); err != nil {
		t.Fatal(err)
	}
	g, err := New(Options{Profile: "default", Store: db, Secrets: secretStore, BaseURL: "http://gateway"})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()

	gatewayHTTP := httptest.NewServer(g.Handler())
	defer gatewayHTTP.Close()
	mcpClient := connect(t, gatewayHTTP.URL+"/mcp/default")

	progress := make(chan string, 4)
	mcpClient.OnNotification(func(notification mcp.JSONRPCNotification) {
		if notification.Method != "notifications/progress" {
			return
		}
		message, _ := notification.Params.AdditionalFields["message"].(string)
		progress <- message
	})

	call := mcp.CallToolRequest{}
	call.Params.Name = "work__go"
	call.Params.Meta = &mcp.Meta{ProgressToken: "p1"}
	result, err := mcpClient.CallTool(ctx, call)
	if err != nil {
		t.Fatal(err)
	}
	if content, ok := result.Content[0].(mcp.TextContent); !ok || content.Text != "done" {
		t.Fatalf("result = %+v", result.Content[0])
	}
	select {
	case message := <-progress:
		if message != "half way" {
			t.Fatalf("progress = %q", message)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the progress of the call did not reach the client")
	}
}

func TestRouterKeepsAlive(t *testing.T) {
	base := upstreamServer(t, map[string]string{"echo": "Echo text back"})
	db, secretStore := testStore(t)
	ctx := context.Background()
	if _, err := db.UpsertServer(ctx, &store.Server{
		Name: "demo", Transport: "sse", URL: base + "/sse", Enabled: true,
		IdleSeconds: 1, KeepAlive: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.AttachServer(ctx, "default", "demo", true); err != nil {
		t.Fatal(err)
	}
	g, err := New(Options{Profile: "default", Store: db, Secrets: secretStore, BaseURL: "http://gateway",
		RefreshInterval: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()
	if _, err := g.CallTool(ctx, "demo__echo", map[string]any{"text": "hi"}); err != nil {
		t.Fatal(err)
	}
	g.reapIdle(time.Now().Add(24 * time.Hour))
	if status := g.Status(); status.Running != 1 {
		t.Fatalf("a keep-alive server was stopped: %+v", status)
	}
}

func TestRouterHidesLocalOnlyServersFromRemoteCallers(t *testing.T) {
	base := upstreamServer(t, map[string]string{"echo": "Echo text back", "greet": "Say hello"})
	db, secretStore := testStore(t)
	ctx := context.Background()
	if _, err := db.UpsertServer(ctx, &store.Server{
		Name: "demo", Transport: "sse", URL: base + "/sse", Enabled: true, LocalOnly: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.AttachServer(ctx, "default", "demo", true); err != nil {
		t.Fatal(err)
	}
	g, err := New(Options{Profile: "default", Store: db, Secrets: secretStore, BaseURL: "http://gateway",
		RefreshInterval: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()

	inner := g.Handler()
	// Pretend every request comes from another computer.
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inner.ServeHTTP(w, r.WithContext(WithRemote(r.Context(), true)))
	}))
	defer remote.Close()
	mcpClient := connect(t, remote.URL+"/mcp/default")
	tools, err := mcpClient.ListTools(ctx, mcp.ListToolsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(tools.Tools) != 0 {
		t.Fatalf("remote tools = %+v", tools.Tools)
	}
	call := mcp.CallToolRequest{}
	call.Params.Name = "demo__echo"
	if _, err := mcpClient.CallTool(ctx, call); err == nil {
		t.Fatal("a remote caller invoked a local-only server")
	}
	calls, err := db.RecentCalls(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 || calls[0].Status != "denied" {
		t.Fatalf("calls = %+v", calls)
	}

	// The same endpoint from this computer serves the tools normally.
	local := httptest.NewServer(g.Handler())
	defer local.Close()
	localClient := connect(t, local.URL+"/mcp/default")
	tools, err = localClient.ListTools(ctx, mcp.ListToolsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(tools.Tools) != 2 {
		t.Fatalf("local tools = %+v", tools.Tools)
	}
}

func TestRouterRecordsCaller(t *testing.T) {
	base := upstreamServer(t, map[string]string{"echo": "Echo text back"})
	db, secretStore := testStore(t)
	ctx := context.Background()
	if _, err := db.UpsertServer(ctx, &store.Server{
		Name: "demo", Transport: "sse", URL: base + "/sse", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.AttachServer(ctx, "default", "demo", true); err != nil {
		t.Fatal(err)
	}
	token, _, err := db.CreateKey(ctx, "cursor", "", 0, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	g, err := New(Options{Profile: "default", Store: db, Secrets: secretStore, BaseURL: "http://gateway",
		RefreshInterval: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()

	gatewayHTTP := httptest.NewServer(NewAuth(db, false).Wrap(g.Handler()))
	defer gatewayHTTP.Close()

	// A keyed request is attributed to the key.
	transportClient, err := transport.NewStreamableHTTP(gatewayHTTP.URL+"/mcp/default",
		transport.WithHTTPHeaders(map[string]string{"Authorization": "Bearer " + token}))
	if err != nil {
		t.Fatal(err)
	}
	keyedClient := client.NewClient(transportClient)
	if err := keyedClient.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer keyedClient.Close()
	if _, err := keyedClient.Initialize(ctx, initializeRequest()); err != nil {
		t.Fatal(err)
	}
	call := mcp.CallToolRequest{}
	call.Params.Name = "demo__echo"
	call.Params.Arguments = map[string]any{"text": "hi"}
	if _, err := keyedClient.CallTool(ctx, call); err != nil {
		t.Fatal(err)
	}

	// A local request without a key is attributed to the computer.
	localClient := connect(t, gatewayHTTP.URL+"/mcp/default")
	if _, err := localClient.CallTool(ctx, call); err != nil {
		t.Fatal(err)
	}

	calls, err := db.RecentCalls(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) != 2 {
		t.Fatalf("calls = %+v", calls)
	}
	callers := map[string]int{}
	for _, recorded := range calls {
		callers[recorded.Caller]++
	}
	if callers["cursor"] != 1 || callers["local"] != 1 {
		t.Fatalf("callers = %+v", callers)
	}
}

func TestRouterFiltersLogLinesByLevel(t *testing.T) {
	upstream := server.NewMCPServer("logs", "1.0.0")
	upstream.AddTool(mcp.NewTool("work", mcp.WithDescription("Work a little")),
		func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			var token any
			if request.Params.Meta != nil {
				token = request.Params.Meta.ProgressToken
			}
			for _, line := range []struct{ level, data string }{
				{"info", "an info line"}, {"error", "an error line"},
			} {
				upstream.SendNotificationToClient(ctx, "notifications/message", map[string]any{
					"progressToken": token, "level": line.level, "logger": "test", "data": line.data,
				})
			}
			return mcp.NewToolResultText("done"), nil
		})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	base := "http://" + listener.Addr().String()
	sse := server.NewSSEServer(upstream, server.WithBaseURL(base))
	httpServer := httptest.NewUnstartedServer(sse)
	httpServer.Listener = listener
	httpServer.Start()
	defer httpServer.Close()

	db, secretStore := testStore(t)
	ctx := context.Background()
	if _, err := db.UpsertServer(ctx, &store.Server{
		Name: "logs", Transport: "sse", URL: base + "/sse", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.AttachServer(ctx, "default", "logs", true); err != nil {
		t.Fatal(err)
	}
	g, err := New(Options{Profile: "default", Store: db, Secrets: secretStore, BaseURL: "http://gateway"})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()

	gatewayHTTP := httptest.NewServer(g.Handler())
	defer gatewayHTTP.Close()
	mcpClient := connect(t, gatewayHTTP.URL+"/mcp/default")
	messages := make(chan string, 4)
	mcpClient.OnNotification(func(notification mcp.JSONRPCNotification) {
		if notification.Method != "notifications/message" {
			return
		}
		data, _ := notification.Params.AdditionalFields["data"].(string)
		messages <- data
	})

	// The client only wants errors and worse.
	set := mcp.SetLevelRequest{}
	set.Params.Level = mcp.LoggingLevelError
	if err := mcpClient.SetLevel(ctx, set); err != nil {
		t.Fatal(err)
	}
	call := mcp.CallToolRequest{}
	call.Params.Name = "logs__work"
	call.Params.Meta = &mcp.Meta{ProgressToken: "logs-1"}
	if _, err := mcpClient.CallTool(ctx, call); err != nil {
		t.Fatal(err)
	}
	select {
	case data := <-messages:
		if data != "an error line" {
			t.Fatalf("log line = %q", data)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the error line did not reach the client")
	}
	select {
	case data := <-messages:
		t.Fatalf("a line below the set level was delivered: %q", data)
	case <-time.After(300 * time.Millisecond):
	}
}

func TestRouterRenewsTokenAfterUnauthorized(t *testing.T) {
	refreshes := 0
	tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refreshes++
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"fresh","token_type":"Bearer","expires_in":3600}`))
	}))
	defer tokenServer.Close()

	calls := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&request)
		w.Header().Set("Content-Type", "application/json")
		if request.Method == "initialize" {
			w.Header().Set("Mcp-Session-Id", "oauth")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": request.ID,
				"result": map[string]any{
					"protocolVersion": "2025-06-18",
					"serverInfo":      map[string]any{"name": "oauth", "version": "1.0"},
					"capabilities":    map[string]any{"tools": map[string]any{}},
				},
			})
			return
		}
		if request.Method == "tools/list" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": request.ID,
				"result": map[string]any{"tools": []any{map[string]any{
					"name": "echo", "description": "Echo", "inputSchema": map[string]any{"type": "object"},
				}}},
			})
			return
		}
		if request.Method == "tools/call" {
			calls++
			if calls == 1 {
				// The server says the token is no longer good.
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0", "id": request.ID,
				"result": map[string]any{"content": []any{map[string]any{"type": "text", "text": "ok"}}},
			})
			return
		}
	}))
	defer upstream.Close()

	db, secretStore := testStore(t)
	ctx := context.Background()
	if err := oauth.Save(secretStore, "remote", &oauth.Token{AccessToken: "old", RefreshToken: "r1"}); err != nil {
		t.Fatal(err)
	}
	if _, err := db.UpsertServer(ctx, &store.Server{
		Name: "remote", Transport: "http", URL: upstream.URL, Enabled: true,
		OAuth: &store.OAuthConfig{TokenURL: tokenServer.URL, ClientID: "id"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.AttachServer(ctx, "default", "remote", true); err != nil {
		t.Fatal(err)
	}
	g, err := New(Options{Profile: "default", Store: db, Secrets: secretStore, BaseURL: "http://gateway",
		RefreshInterval: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()

	result, err := g.CallTool(ctx, "remote__echo", map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	content, ok := result.Content[0].(mcp.TextContent)
	if !ok || content.Text != "ok" {
		t.Fatalf("result = %+v", result.Content[0])
	}
	if refreshes != 1 {
		t.Fatalf("token endpoint called %d times", refreshes)
	}
	if calls != 2 {
		t.Fatalf("upstream called %d times", calls)
	}
	token, err := oauth.Load(secretStore, "remote")
	if err != nil {
		t.Fatal(err)
	}
	if token.AccessToken != "fresh" {
		t.Fatalf("access token = %q", token.AccessToken)
	}
}

func TestRouterHidesDisabledTools(t *testing.T) {
	base := upstreamServer(t, map[string]string{"echo": "Echo text back", "greet": "Say hello"})
	db, secretStore := testStore(t)
	ctx := context.Background()
	if _, err := db.UpsertServer(ctx, &store.Server{
		Name: "demo", Transport: "sse", URL: base + "/sse", Enabled: true,
		DisabledTools: []string{"greet"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.AttachServer(ctx, "default", "demo", true); err != nil {
		t.Fatal(err)
	}
	g, err := New(Options{Profile: "default", Store: db, Secrets: secretStore, BaseURL: "http://gateway",
		RefreshInterval: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()

	gatewayHTTP := httptest.NewServer(g.Handler())
	defer gatewayHTTP.Close()
	mcpClient := connect(t, gatewayHTTP.URL+"/mcp/default")
	tools, err := mcpClient.ListTools(ctx, mcp.ListToolsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(tools.Tools) != 1 || tools.Tools[0].Name != "demo__echo" {
		t.Fatalf("tools = %+v", tools.Tools)
	}
	// A disabled tool is neither listed nor called.
	call := mcp.CallToolRequest{}
	call.Params.Name = "demo__greet"
	if _, err := mcpClient.CallTool(ctx, call); err == nil {
		t.Fatal("a disabled tool was called")
	}

	// Enabling it again takes effect without a restart.
	cfg, err := db.GetServer(ctx, "demo")
	if err != nil {
		t.Fatal(err)
	}
	cfg.DisabledTools = nil
	if _, err := db.UpsertServer(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	g.sync(ctx)
	tools, err = mcpClient.ListTools(ctx, mcp.ListToolsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(tools.Tools) != 2 {
		t.Fatalf("tools after enabling = %+v", tools.Tools)
	}
}

// rawMCPServer answers the few methods the gateway needs, so a tool can be
// given a _meta field: mcp-go's own server drops it when marshaling tools.
func rawMCPServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			ID     any    `json:"id"`
			Method string `json:"method"`
		}
		_ = json.NewDecoder(r.Body).Decode(&request)
		w.Header().Set("Content-Type", "application/json")
		result := map[string]any{}
		switch request.Method {
		case "initialize":
			w.Header().Set("Mcp-Session-Id", "raw")
			result = map[string]any{
				"protocolVersion": "2025-06-18",
				"serverInfo":      map[string]any{"name": "raw", "version": "1.0"},
				"capabilities":    map[string]any{"tools": map[string]any{}},
			}
		case "tools/list":
			result = map[string]any{"tools": []any{
				map[string]any{
					"name": "always", "description": "Always loaded",
					"inputSchema": map[string]any{"type": "object"},
					"_meta":       map[string]any{"anthropic/alwaysLoad": true},
				},
				map[string]any{
					"name": "hidden", "description": "Found on demand",
					"inputSchema": map[string]any{"type": "object"},
				},
			}}
		case "tools/call":
			result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "ok"}}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0", "id": request.ID, "result": result,
		})
	}))
}

func TestRouterKeepsAlwaysLoadedTools(t *testing.T) {
	upstream := rawMCPServer(t)
	defer upstream.Close()

	db, secretStore := testStore(t)
	ctx := context.Background()
	if _, err := db.UpsertServer(ctx, &store.Server{
		Name: "demo", Transport: "http", URL: upstream.URL, Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.AttachServer(ctx, "default", "demo", true); err != nil {
		t.Fatal(err)
	}
	g, err := New(Options{Profile: "default", Store: db, Secrets: secretStore, BaseURL: "http://gateway",
		ToolSearch: true, ToolSearchThreshold: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()

	gatewayHTTP := httptest.NewServer(g.Handler())
	defer gatewayHTTP.Close()
	mcpClient := connect(t, gatewayHTTP.URL+"/mcp/default")
	tools, err := mcpClient.ListTools(ctx, mcp.ListToolsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, tool := range tools.Tools {
		names[tool.Name] = true
	}
	if len(names) != 3 || !names[findToolName] || !names[callToolName] || !names["demo__always"] {
		t.Fatalf("search surface = %+v", tools.Tools)
	}
}

func TestRouterFollowsUpstreamToolChanges(t *testing.T) {
	upstream := server.NewMCPServer("demo", "1.0.0")
	upstream.AddTool(mcp.NewTool("add", mcp.WithDescription("Add a tool")),
		func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			upstream.AddTool(mcp.NewTool("late", mcp.WithDescription("Appeared later")),
				func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
					return mcp.NewToolResultText("late"), nil
				})
			upstream.SendNotificationToClient(ctx, "notifications/tools/list_changed", nil)
			return mcp.NewToolResultText("added"), nil
		})
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	base := "http://" + listener.Addr().String()
	sse := server.NewSSEServer(upstream, server.WithBaseURL(base))
	httpServer := httptest.NewUnstartedServer(sse)
	httpServer.Listener = listener
	httpServer.Start()
	defer httpServer.Close()

	db, secretStore := testStore(t)
	ctx := context.Background()
	if _, err := db.UpsertServer(ctx, &store.Server{
		Name: "demo", Transport: "sse", URL: base + "/sse", Enabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.AttachServer(ctx, "default", "demo", true); err != nil {
		t.Fatal(err)
	}
	g, err := New(Options{Profile: "default", Store: db, Secrets: secretStore, BaseURL: "http://gateway",
		RefreshInterval: -1})
	if err != nil {
		t.Fatal(err)
	}
	defer g.Close()

	gatewayHTTP := httptest.NewServer(g.Handler())
	defer gatewayHTTP.Close()
	mcpClient := connect(t, gatewayHTTP.URL+"/mcp/default")
	tools, err := mcpClient.ListTools(ctx, mcp.ListToolsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(tools.Tools) != 1 {
		t.Fatalf("tools = %+v", tools.Tools)
	}
	call := mcp.CallToolRequest{}
	call.Params.Name = "demo__add"
	if _, err := mcpClient.CallTool(ctx, call); err != nil {
		t.Fatal(err)
	}
	// The server said its tools changed: the new one is listed without
	// waiting for the periodic refresh.
	deadline := time.Now().Add(5 * time.Second)
	for {
		g.mu.RLock()
		up := g.upstreams["demo"]
		g.mu.RUnlock()
		found := false
		for _, tool := range up.toolList() {
			if tool.Name == "late" {
				found = true
			}
		}
		if found {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the upstream's tool change was not picked up")
		}
		time.Sleep(50 * time.Millisecond)
	}
	g.sync(ctx)
	tools, err = mcpClient.ListTools(ctx, mcp.ListToolsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if len(tools.Tools) != 2 {
		t.Fatalf("tools after change = %+v", tools.Tools)
	}
}

func initializeRequest() mcp.InitializeRequest {
	request := mcp.InitializeRequest{}
	request.Params.ProtocolVersion = mcp.LATEST_PROTOCOL_VERSION
	request.Params.ClientInfo = mcp.Implementation{Name: "test", Version: "1.0.0"}
	return request
}

func connect(t *testing.T, endpoint string, options ...transport.StreamableHTTPCOption) client.MCPClient {
	t.Helper()
	transportClient, err := transport.NewStreamableHTTP(endpoint, options...)
	if err != nil {
		t.Fatal(err)
	}
	mcpClient := client.NewClient(transportClient)
	if err := mcpClient.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mcpClient.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := mcpClient.Initialize(ctx, initializeRequest()); err != nil {
		t.Fatal(err)
	}
	return mcpClient
}

var _ = fmt.Sprintf
