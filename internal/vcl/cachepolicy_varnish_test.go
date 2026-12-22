package vcl

import (
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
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

// get requests path and returns the response with its body drained. hdr is a
// list of header name, value pairs.
func (g *cacheGateway) get(path string, hdr ...string) *http.Response {
	g.t.Helper()
	req, err := http.NewRequest(http.MethodGet, g.base+path, nil)
	if err != nil {
		g.t.Fatalf("http.NewRequest(%s): %v", path, err)
	}
	req.Host = cacheTestHost
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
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

// TestCachePolicyTTL checks defaultTTL and forcedTTL against origin headers,
// on passed requests and across a retry, and that ghost's internal headers
// stay internal.
func TestCachePolicyTTL(t *testing.T) {
	var leaked atomic.Value
	leaked.Store("")
	var flaky atomic.Int32
	origin := func(w http.ResponseWriter, r *http.Request) {
		for name := range maps.Keys(r.Header) {
			if strings.HasPrefix(name, "X-Ghost-") {
				leaked.Store(r.URL.Path + ": " + name)
			}
		}
		for _, name := range []string{"Cache-Control", "Set-Cookie"} {
			if v := r.Header.Get("Want-" + name); v != "" {
				w.Header().Set(name, v)
			}
		}
		if r.URL.Path == "/retry" && flaky.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}
	userVCL := exposeBerespVCL + `
sub vcl_recv {
    if (req.http.X-User-Pass) { return (pass); }
}
sub vcl_backend_response {
    if (beresp.status == 503 && bereq.retries == 0) { return (retry); }
}
`
	g := startCacheGateway(t, userVCL, origin, map[string]*ghost.CachePolicy{
		"/default":     {DefaultTTLSeconds: intPtr(60)},
		"/default-cc":  {DefaultTTLSeconds: intPtr(60)},
		"/forced":      {ForcedTTLSeconds: intPtr(300)},
		"/forced-pass": {ForcedTTLSeconds: intPtr(300)},
		"/retry":       {ForcedTTLSeconds: intPtr(300)},
	})

	expectHeaders(t, g.get("/default"), map[string]string{"X-TTL": "60.000"})
	expectHeaders(t, g.get("/default-cc", "Want-Cache-Control", "max-age=5"),
		map[string]string{"X-TTL": "5.000", "Cache-Control": "max-age=5"})

	cookie := []string{"Want-Cache-Control", "max-age=5", "Want-Set-Cookie", "a=b"}
	expectHeaders(t, g.get("/forced", cookie...),
		map[string]string{"X-TTL": "300.000", "Set-Cookie": "", "Cache-Control": ""})
	expectHeaders(t, g.get("/forced"), map[string]string{"X-Hits": "1"})

	// A pass decided by user VCL goes to one client and keeps its headers.
	expectHeaders(t, g.get("/forced-pass", append(cookie, "X-User-Pass", "1")...),
		map[string]string{"Set-Cookie": "a=b", "Cache-Control": "max-age=5"})

	resp := g.get("/retry")
	if resp.StatusCode != http.StatusOK || flaky.Load() != 2 {
		t.Errorf("/retry: status %d after %d fetches, want 200 after 2", resp.StatusCode, flaky.Load())
	}
	expectHeaders(t, resp, map[string]string{"X-TTL": "300.000"})

	if h := leaked.Load(); h != "" {
		t.Errorf("internal header reached the origin: %s", h)
	}
}

// TestCachePolicyReloadDuringFetch checks that a response is cached by the
// policy in force when it arrives, and not at all if the policy is gone.
func TestCachePolicyReloadDuringFetch(t *testing.T) {
	arrived, release := make(chan struct{}), make(chan struct{})
	origin := func(w http.ResponseWriter, _ *http.Request) {
		arrived <- struct{}{}
		<-release
	}
	g := startCacheGateway(t, exposeBerespVCL+`
sub vcl_backend_response { set beresp.http.X-Uncacheable = beresp.uncacheable; }
`, origin, map[string]*ghost.CachePolicy{
		"/changed": {ForcedTTLSeconds: intPtr(300)},
		"/removed": {ForcedTTLSeconds: intPtr(300)},
	})

	// Fetch path, run reload while the origin is holding the response.
	during := func(path string, reload func()) *http.Response {
		done := make(chan *http.Response)
		go func() {
			defer close(done) // get may end the goroutine through t.Fatalf
			done <- g.get(path)
		}()
		<-arrived
		reload()
		release <- struct{}{}
		return <-done
	}

	expectHeaders(t, during("/changed", func() {
		g.reload(map[string]*ghost.CachePolicy{
			"/changed": {ForcedTTLSeconds: intPtr(7)},
			"/removed": {ForcedTTLSeconds: intPtr(300)},
		}, true)
	}), map[string]string{"X-TTL": "7.000"})

	expectHeaders(t, during("/removed", func() {
		g.reload(map[string]*ghost.CachePolicy{"/changed": {ForcedTTLSeconds: intPtr(7)}}, true)
	}), map[string]string{"X-TTL": "0.000", "X-Grace": "0.000"})
}

// TestCachePolicyOverrides checks cacheRuleOverrides against the response's
// status and headers.
func TestCachePolicyOverrides(t *testing.T) {
	var status atomic.Int32
	origin := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "max-age=60")
		w.Header().Set("X-Live", r.URL.Query().Get("live"))
		w.WriteHeader(int(status.Load()))
	}
	policy := &ghost.CachePolicy{
		ForcedTTLSeconds: intPtr(300),
		GraceSeconds:     intPtr(30),
		Overrides: []ghost.CacheOverride{
			{Status: []ghost.StatusRange{{Min: 404, Max: 404}}, ForcedTTLSeconds: intPtr(1), GraceSeconds: intPtr(0)},
			{Status: []ghost.StatusRange{{Min: 500, Max: 599}}, Uncacheable: true},
			{
				ResponseHeaders:   []ghost.HeaderMatch{{Name: "X-Live", Value: "^(yes|1)$", Type: ghost.MatchTypeRegularExpression}},
				DefaultTTLSeconds: intPtr(5),
			},
		},
	}
	g := startCacheGateway(t, exposeBerespVCL, origin, map[string]*ghost.CachePolicy{"/a": policy})

	for _, tt := range []struct {
		name   string
		path   string
		status int32
		want   map[string]string
	}{
		{"no rule matches", "/a?1", 200, map[string]string{"X-TTL": "300.000", "X-Grace": "30.000"}},
		{"status rule", "/a?2", 404, map[string]string{"X-TTL": "1.000", "X-Grace": "0.000"}},
		{"uncacheable class", "/a?3", 502, map[string]string{"X-TTL": "0.000", "X-Grace": "0.000"}},
		{"header rule, origin Cache-Control wins over its defaultTTL", "/a?live=yes", 200, map[string]string{"X-TTL": "60.000", "X-Grace": "30.000"}},
		{"first match wins", "/a?live=1", 404, map[string]string{"X-TTL": "1.000"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			status.Store(tt.status)
			resp := g.get(tt.path)
			if resp.StatusCode != int(tt.status) {
				t.Errorf("status = %d, want %d", resp.StatusCode, tt.status)
			}
			expectHeaders(t, resp, tt.want)
		})
	}

	// An uncacheable response is not served from cache, and does not keep the
	// next good one out of it.
	status.Store(502)
	expectHeaders(t, g.get("/a?3"), map[string]string{"X-Hits": "0"})
	status.Store(200)
	g.get("/a?3")
	expectHeaders(t, g.get("/a?3"), map[string]string{"X-Hits": "1", "X-TTL": "300.000"})
}

// TestCachePolicyKeepsStale checks what a background fetch does to the object
// in grace: a 5xx that must not be cached leaves it alone, anything else
// replaces it.
func TestCachePolicyKeepsStale(t *testing.T) {
	var status atomic.Int32
	status.Store(200)
	origin := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(int(status.Load())) }
	policy := &ghost.CachePolicy{
		ForcedTTLSeconds: intPtr(300),
		GraceSeconds:     intPtr(60),
		Overrides: []ghost.CacheOverride{
			{Status: []ghost.StatusRange{{Min: 400, Max: 599}}, Uncacheable: true},
		},
	}
	policies := map[string]*ghost.CachePolicy{"/5xx": policy, "/404": policy, "/nobackends": policy}
	// Objects expire at once, so every later request is a grace hit.
	g := startCacheGateway(t, `vcl 4.1;
sub vcl_backend_response {
    if (beresp.status == 200) { set beresp.ttl = 1ms; }
}
`, origin, policies)

	// poll requests path for a while, giving background fetches time to land,
	// and returns the last status and whether it ever differed from 200.
	poll := func(path string) (last int, changed bool) {
		for range 10 {
			last = g.get(path).StatusCode
			changed = changed || last != http.StatusOK
			time.Sleep(30 * time.Millisecond)
		}
		return last, changed
	}
	for path := range policies {
		g.get(path)
	}
	time.Sleep(10 * time.Millisecond)

	status.Store(503)
	if last, changed := poll("/5xx"); changed {
		t.Errorf("/5xx: origin's 503 replaced the stale object (last status %d)", last)
	}
	status.Store(404)
	if last, _ := poll("/404"); last != http.StatusNotFound {
		t.Errorf("/404: status %d, want the origin's 404 to replace the stale object", last)
	}
	g.reload(policies, false)
	if last, changed := poll("/nobackends"); changed {
		t.Errorf("/nobackends: ghost's 500 replaced the stale object (last status %d)", last)
	}
}

// TestCachePolicyRetryBeforeKeepStale checks that user VCL can retry a failed
// background fetch, and that the retry's good response is stored.
func TestCachePolicyRetryBeforeKeepStale(t *testing.T) {
	var fetches atomic.Int32
	origin := func(w http.ResponseWriter, _ *http.Request) {
		n := fetches.Add(1)
		w.Header().Set("X-Fetch", strconv.Itoa(int(n)))
		if n == 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}
	g := startCacheGateway(t, `vcl 4.1;
sub vcl_backend_response {
    if (beresp.status == 503 && bereq.retries == 0) { return (retry); }
    if (beresp.http.X-Fetch == "1") { set beresp.ttl = 1ms; }
}
`, origin, map[string]*ghost.CachePolicy{"/a": {
		ForcedTTLSeconds: intPtr(300),
		GraceSeconds:     intPtr(60),
		Overrides: []ghost.CacheOverride{
			{Status: []ghost.StatusRange{{Min: 500, Max: 599}}, Uncacheable: true},
		},
	}})

	g.get("/a")
	time.Sleep(10 * time.Millisecond)
	var last string
	for range 50 {
		if last = g.get("/a").Header.Get("X-Fetch"); last == "3" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if last != "3" || fetches.Load() != 3 {
		t.Errorf("serving fetch %s after %d fetches, want fetch 3 of 3", last, fetches.Load())
	}
}

// TestCachePolicyForcedTTLNoStore checks that forcedTTL beats the origin's
// Cache-Control, no-store and private included.
func TestCachePolicyForcedTTLNoStore(t *testing.T) {
	origin := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", r.URL.Query().Get("cc"))
	}
	g := startCacheGateway(t, exposeBerespVCL, origin, map[string]*ghost.CachePolicy{
		"/a": {ForcedTTLSeconds: intPtr(300)},
	})
	for _, cc := range []string{"no-store", "private"} {
		g.get("/a?cc=" + cc)
		expectHeaders(t, g.get("/a?cc="+cc), map[string]string{"X-TTL": "300.000", "X-Hits": "1"})
	}
}
