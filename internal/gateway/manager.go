package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/tk103331/mymcp/internal/secrets"
	"github.com/tk103331/mymcp/internal/store"
)

// Manager serves every profile of one MyMCP data directory. The profiles
// share one pool of server connections, so a server that several profiles
// have runs once.
type Manager struct {
	store    *store.DB
	secrets  *secrets.Store
	pool     *Pool
	baseURL  string
	gateways map[string]*Gateway
	mux      *http.ServeMux
}

// ManagerOptions configures every profile's gateway.
type ManagerOptions struct {
	BaseURL             string
	ToolSearch          bool
	ToolSearchThreshold int
	// CallTimeout is how long one tool call may take.
	CallTimeout time.Duration
	// RefreshInterval is how often the gateways look at the registry.
	RefreshInterval time.Duration
}

// NewManager builds the gateways of every profile.
func NewManager(ctx context.Context, db *store.DB, secretStore *secrets.Store, opts ManagerOptions) (*Manager, error) {
	if _, err := db.EnsureDefaultProfile(ctx); err != nil {
		return nil, err
	}
	profiles, err := db.ListProfiles(ctx)
	if err != nil {
		return nil, err
	}
	m := &Manager{
		store:    db,
		secrets:  secretStore,
		pool:     NewPool(secretStore),
		baseURL:  opts.BaseURL,
		gateways: map[string]*Gateway{},
		mux:      http.NewServeMux(),
	}
	for _, profile := range profiles {
		g, err := New(Options{
			Profile: profile.Name, Store: db, Secrets: secretStore, Pool: m.pool, BaseURL: opts.BaseURL,
			ToolSearch: opts.ToolSearch, ToolSearchThreshold: opts.ToolSearchThreshold,
			CallTimeout: opts.CallTimeout, RefreshInterval: opts.RefreshInterval,
		})
		if err != nil {
			m.Close()
			return nil, err
		}
		m.gateways[profile.Name] = g
		m.mux.Handle("/mcp/"+profile.Name, g.Handler())
		m.mux.Handle("/mcp/"+profile.Name+"/", g.Handler())
	}
	m.mux.HandleFunc("/healthz", m.health)
	m.mux.HandleFunc("/metrics", m.metrics)
	m.mux.HandleFunc("/dashboard", m.dashboard)
	m.mux.HandleFunc("/api/usage/summary", m.usageSummary)
	m.mux.HandleFunc("/api/usage/series", m.usageSeries)
	m.mux.HandleFunc("/api/usage/calls", m.usageCalls)
	m.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			http.Redirect(w, r, "/dashboard", http.StatusFound)
			return
		}
		http.NotFound(w, r)
	})
	return m, nil
}

// Handler serves every profile and the health endpoint.
func (m *Manager) Handler() http.Handler { return m.mux }

// BaseURL is the address clients use.
func (m *Manager) BaseURL() string { return m.baseURL }

// Tools lists one profile's aggregated tools for the debug page.
func (m *Manager) Tools(profile string) ([]ToolInfo, error) {
	g, ok := m.gateways[profile]
	if !ok {
		return nil, fmt.Errorf("profile %q not found", profile)
	}
	return g.Tools(), nil
}

// ServerDetail returns one upstream server's live capabilities.
func (m *Manager) ServerDetail(ctx context.Context, profile, server string) (*ServerDetail, error) {
	g, ok := m.gateways[profile]
	if !ok {
		return nil, fmt.Errorf("profile %q not found", profile)
	}
	return g.ServerDetail(ctx, server)
}

// ServerTools returns the tool names one server offers, from any profile
// that runs it. It connects the upstream when it is not running yet.
func (m *Manager) ServerTools(ctx context.Context, server string) ([]string, error) {
	for _, g := range m.gateways {
		if !g.HasServer(server) {
			continue
		}
		detail, err := g.ServerDetail(ctx, server)
		if err != nil {
			return nil, err
		}
		names := make([]string, 0, len(detail.Tools))
		for _, tool := range detail.Tools {
			names = append(names, tool.Name)
		}
		return names, nil
	}
	return nil, fmt.Errorf("server %q is not attached to a profile", server)
}

// CallTool invokes a tool in one profile and records the call.
func (m *Manager) CallTool(ctx context.Context, profile, name string, args map[string]any) (*mcp.CallToolResult, error) {
	g, ok := m.gateways[profile]
	if !ok {
		return nil, fmt.Errorf("profile %q not found", profile)
	}
	return g.CallTool(ctx, name, args)
}

// Statuses reports each profile.
func (m *Manager) Statuses() map[string]Status {
	out := make(map[string]Status, len(m.gateways))
	for name, g := range m.gateways {
		out[name] = g.Status()
	}
	return out
}

// Close ends every upstream.
func (m *Manager) Close() {
	for name, g := range m.gateways {
		log.Printf("closing profile %s", name)
		g.Close()
	}
	m.pool.Close()
}

func (m *Manager) health(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(struct {
		Version  string            `json:"version"`
		Profiles map[string]Status `json:"profiles"`
	}{Version: Version, Profiles: m.Statuses()})
}
