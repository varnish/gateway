package vcl

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/varnish/gateway/internal/ghost"
	"github.com/varnish/gateway/internal/varnishtest"
)

const cacheTestHost = "cache.example.com"

// exposeBerespVCL is user VCL that copies the effective cache attributes onto
// the response, so tests can assert them without waiting for objects to expire.
const exposeBerespVCL = `vcl 4.1;

sub vcl_backend_response {
    set beresp.http.X-TTL = beresp.ttl;
    set beresp.http.X-Grace = beresp.grace;
    set beresp.http.X-Keep = beresp.keep;
}

sub vcl_deliver {
    set resp.http.X-Hits = obj.hits;
}
`

// cacheGateway is a varnishd running the generated gateway VCL in front of an
// httptest origin, with one exact-path route per cache policy.
type cacheGateway struct {
	t         *testing.T
	ghostPath string
	origin    *net.TCPAddr
	base      string
}

// reload rewrites ghost.json and triggers a ghost reload. With hasBackends
// false every route is left without endpoints.
func (g *cacheGateway) reload(policies map[string]*ghost.CachePolicy, hasBackends bool) {
	g.t.Helper()
	g.writeConfig(policies, hasBackends)
	if resp := g.get("/.varnish-ghost/reload"); resp.StatusCode != http.StatusOK {
		g.t.Fatalf("ghost reload: status %d (%s)", resp.StatusCode, resp.Header.Get("X-Ghost-Error"))
	}
}

// startCacheGateway runs the preamble, userVCL and postamble in a real
// varnishd. policies maps an exact path to the cache policy of its route.
func startCacheGateway(t *testing.T, userVCL string, origin http.HandlerFunc, policies map[string]*ghost.CachePolicy) *cacheGateway {
	t.Helper()
	v := varnishtest.Start(t)

	srv := httptest.NewServer(origin)
	t.Cleanup(srv.Close)

	g := &cacheGateway{
		t:         t,
		ghostPath: filepath.Join(t.TempDir(), "ghost.json"),
		origin:    srv.Listener.Addr().(*net.TCPAddr),
	}
	g.writeConfig(policies, true)

	src, err := generateMaster(g.ghostPath, 0, userVCL)
	if err != nil {
		t.Fatalf("generateMaster: %v", err)
	}
	if err := v.LoadVCL("gateway", src); err != nil {
		t.Fatalf("load gateway VCL: %v", err)
	}
	if err := v.Use("gateway"); err != nil {
		t.Fatalf("vcl.use gateway: %v", err)
	}
	if err := v.Start(); err != nil {
		t.Fatalf("start child: %v\n%s", err, v.Log())
	}
	g.base = "http://" + v.ListenAddr()
	return g
}

// writeConfig writes ghost.json using the chaperone's own types.
func (g *cacheGateway) writeConfig(policies map[string]*ghost.CachePolicy, hasBackends bool) {
	g.t.Helper()
	cfg := ghost.NewConfig()
	backends := []ghost.Backend{}
	if hasBackends {
		backends = append(backends, ghost.Backend{Address: g.origin.IP.String(), Port: g.origin.Port})
	}
	var routes []ghost.RouteBackends
	cfg.CachePolicies = make(map[string]*ghost.CachePolicy, len(policies))
	for path, cp := range policies {
		cfg.CachePolicies["default"+path] = cp
		routes = append(routes, ghost.RouteBackends{
			PathMatch:     &ghost.PathMatch{Type: ghost.PathMatchExact, Value: path},
			BackendGroups: []ghost.BackendGroup{{Weight: 100, Backends: backends}},
			Priority:      100,
			CachePolicy:   "default" + path,
		})
	}
	cfg.VHosts[cacheTestHost] = ghost.VHostConfig{Routes: routes}
	if err := ghost.WriteConfig(g.ghostPath, cfg); err != nil {
		g.t.Fatalf("ghost.WriteConfig(%s): %v", g.ghostPath, err)
	}
}

// get requests path and returns the response with its body drained.
func (g *cacheGateway) get(path string) *http.Response {
	g.t.Helper()
	req, err := http.NewRequest(http.MethodGet, g.base+path, nil)
	if err != nil {
		g.t.Fatalf("http.NewRequest(%s): %v", path, err)
	}
	req.Host = cacheTestHost
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		g.t.Fatalf("GET %s: %v", path, err)
	}
	defer resp.Body.Close()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		g.t.Fatalf("read body of %s: %v", path, err)
	}
	return resp
}

func expectHeaders(t *testing.T, resp *http.Response, want map[string]string) {
	t.Helper()
	for name, value := range want {
		if got := resp.Header.Get(name); got != value {
			t.Errorf("%s = %q, want %q", name, got, value)
		}
	}
}

func intPtr(i int) *int { return &i }

// TestCachePolicyGraceKeep checks that an explicit zero grace or keep reaches
// the object, and that an unset one leaves Varnish's default (10s and 0s).
func TestCachePolicyGraceKeep(t *testing.T) {
	origin := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }
	g := startCacheGateway(t, exposeBerespVCL, origin, map[string]*ghost.CachePolicy{
		"/unset": {DefaultTTLSeconds: intPtr(60)},
		"/zero":  {DefaultTTLSeconds: intPtr(60), GraceSeconds: intPtr(0), KeepSeconds: intPtr(0)},
		"/set":   {DefaultTTLSeconds: intPtr(60), GraceSeconds: intPtr(30), KeepSeconds: intPtr(90)},
	})

	expectHeaders(t, g.get("/unset"), map[string]string{"X-TTL": "60.000", "X-Grace": "10.000", "X-Keep": "0.000"})
	expectHeaders(t, g.get("/zero"), map[string]string{"X-TTL": "60.000", "X-Grace": "0.000", "X-Keep": "0.000"})
	expectHeaders(t, g.get("/set"), map[string]string{"X-TTL": "60.000", "X-Grace": "30.000", "X-Keep": "90.000"})
}

// TestCachePolicyNoBackends checks that ghost's own "no backends" 500 never
// gets the policy's TTL, and that cached objects outlive their backends.
func TestCachePolicyNoBackends(t *testing.T) {
	origin := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }
	policies := map[string]*ghost.CachePolicy{
		"/cold": {ForcedTTLSeconds: intPtr(300)},
		"/warm": {ForcedTTLSeconds: intPtr(300)},
	}
	// Returning from vcl_backend_response skips builtin.vcl, whose handling of
	// Cache-Control: no-store would otherwise hide a policy TTL on the 500.
	g := startCacheGateway(t, exposeBerespVCL+"sub vcl_backend_response { return (deliver); }\n", origin, policies)

	if resp := g.get("/warm"); resp.StatusCode != http.StatusOK {
		t.Fatalf("/warm with backends: status %d, want 200", resp.StatusCode)
	}

	g.reload(policies, false)
	resp := g.get("/cold")
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("/cold without backends: status %d, want 500", resp.StatusCode)
	}
	if got := resp.Header.Get("X-TTL"); got == "300.000" {
		t.Errorf("the no-backends 500 got the policy TTL")
	}
	if resp := g.get("/warm"); resp.StatusCode != http.StatusOK || resp.Header.Get("X-Hits") != "1" {
		t.Errorf("/warm without backends: status %d, hits %s; want a cached 200",
			resp.StatusCode, resp.Header.Get("X-Hits"))
	}

	g.reload(policies, true)
	if resp := g.get("/cold"); resp.StatusCode != http.StatusOK {
		t.Errorf("/cold after recovery: status %d, want 200", resp.StatusCode)
	}
}
