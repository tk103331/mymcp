package gateway

import (
	"context"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/tk103331/mymcp/internal/store"
)

type callerKey struct{}
type remoteKey struct{}

// WithRemote marks a request that came from another computer.
func WithRemote(ctx context.Context, remote bool) context.Context {
	return context.WithValue(ctx, remoteKey{}, remote)
}

// RemoteFromContext says whether a request came from another computer.
func RemoteFromContext(ctx context.Context) bool {
	remote, _ := ctx.Value(remoteKey{}).(bool)
	return remote
}

// WithCaller records who made a request, for the usage log.
func WithCaller(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, callerKey{}, name)
}

// CallerFromContext is the caller of a request: a gateway key's name, or
// "local" for a request from this computer without a key.
func CallerFromContext(ctx context.Context) string {
	name, _ := ctx.Value(callerKey{}).(string)
	return name
}

// maxBody is how large a request to the gateway may be. A tool call carries
// its arguments, not a file.
const maxBody = 4 << 20

// Auth checks gateway keys and per-key rate limits. Loopback clients are
// allowed without a key unless require is set; other clients always need one.
type Auth struct {
	store   *store.DB
	require bool
	mu      sync.Mutex
	buckets map[string]*bucket
}

type bucket struct {
	minute int64
	count  int
}

// NewAuth builds the middleware state.
func NewAuth(db *store.DB, require bool) *Auth {
	return &Auth{store: db, require: require, buckets: map[string]*bucket{}}
}

// Wrap protects next.
func (a *Auth) Wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := bearer(r)
		remote := !loopbackRequest(r)
		// The dashboard and usage API are local admin surfaces, not part of
		// the MCP endpoint. Keep them off the network even with a key.
		if remote && !strings.HasPrefix(r.URL.Path, "/mcp/") && r.URL.Path != "/healthz" {
			http.Error(w, "not available remotely", http.StatusNotFound)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/mcp/") {
			// A page on another site must not be able to use the local
			// gateway, and a request must not be larger than a tool call.
			if !originAllowed(r) {
				http.Error(w, "not allowed from this origin", http.StatusForbidden)
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, maxBody)
		}
		caller := ""
		if token == "" {
			if a.require || remote {
				http.Error(w, "missing gateway key", http.StatusUnauthorized)
				return
			}
			caller = "local"
		} else {
			key, err := a.store.ValidateKey(r.Context(), token)
			if err != nil {
				http.Error(w, err.Error(), http.StatusUnauthorized)
				return
			}
			if key.Profile != "" {
				profile := profileOfPath(r.URL.Path)
				if profile != "" && profile != key.Profile {
					http.Error(w, "key is not allowed for this profile", http.StatusForbidden)
					return
				}
			}
			if key.RatePerMin > 0 && !a.allow(key.ID, key.RatePerMin) {
				http.Error(w, "rate limit exceeded", http.StatusTooManyRequests)
				return
			}
			caller = key.Name
		}
		ctx := WithCaller(WithRemote(r.Context(), remote), caller)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// originAllowed says whether a request from a page may use the gateway. Only
// a page of this computer may: the gateway holds the user's servers.
func originAllowed(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return true
	}
	if origin == "null" {
		return false
	}
	parsed, err := url.Parse(origin)
	if err != nil {
		return false
	}
	host := parsed.Hostname()
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func (a *Auth) allow(id string, rate int) bool {
	now := time.Now().Truncate(time.Minute).Unix()
	a.mu.Lock()
	defer a.mu.Unlock()
	b := a.buckets[id]
	if b == nil || b.minute != now {
		b = &bucket{minute: now}
		a.buckets[id] = b
	}
	if b.count >= rate {
		return false
	}
	b.count++
	return true
}

func bearer(r *http.Request) string {
	if value := r.Header.Get("X-Mymcp-Key"); value != "" {
		return strings.TrimSpace(value)
	}
	header := r.Header.Get("Authorization")
	if len(header) > 7 && strings.EqualFold(header[:7], "Bearer ") {
		return strings.TrimSpace(header[7:])
	}
	return ""
}

func profileOfPath(path string) string {
	rest, ok := strings.CutPrefix(path, "/mcp/")
	if !ok {
		return ""
	}
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		return rest[:i]
	}
	return rest
}

func loopbackRequest(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
