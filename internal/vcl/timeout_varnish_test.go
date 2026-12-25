package vcl

import (
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/varnish/gateway/internal/ghost"
	"github.com/varnish/gateway/internal/varnishtest"
)

// TestRouteTimeoutWithUserVCL checks the route timeout in a real varnishd when
// user VCL retries a fetch or picks its own error status.
func TestRouteTimeoutWithUserVCL(t *testing.T) {
	v := varnishtest.Start(t)

	const slow = 2 * time.Second
	var retryFetches atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/retry":
			// The first attempt fails at once; the second one is too slow.
			if retryFetches.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			time.Sleep(slow)
		case "/slow":
			time.Sleep(slow)
		}
	}))
	t.Cleanup(srv.Close)
	origin := srv.Listener.Addr().(*net.TCPAddr)

	ghostPath := filepath.Join(t.TempDir(), "ghost.json")
	cfg := ghost.NewConfig()
	cfg.VHosts[cacheTestHost] = ghost.VHostConfig{Routes: []ghost.RouteBackends{{
		PathMatch: &ghost.PathMatch{Type: ghost.PathMatchPathPrefix, Value: "/"},
		BackendGroups: []ghost.BackendGroup{{
			Weight:   100,
			Backends: []ghost.Backend{{Address: origin.IP.String(), Port: origin.Port}},
		}},
		Priority:         100,
		BackendTimeoutMs: 300,
	}}}
	if err := ghost.WriteConfig(ghostPath, cfg); err != nil {
		t.Fatalf("ghost.WriteConfig(%s): %v", ghostPath, err)
	}

	src, err := generateMaster(ghostPath, 0, `vcl 4.1;
sub vcl_backend_response {
    if (beresp.status == 503 && bereq.retries == 0) { return (retry); }
    if (bereq.url == "/forbidden") { return (error(403)); }
}
`)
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
	g := &cacheGateway{t: t, ghostPath: ghostPath, origin: origin, base: "http://" + v.ListenAddr()}
	if resp := g.get("/.varnish-ghost/reload"); resp.StatusCode != http.StatusOK {
		t.Fatalf("ghost reload: status %d", resp.StatusCode)
	}

	for _, tt := range []struct {
		path string
		want int
	}{
		{"/fast", http.StatusOK},
		{"/slow", http.StatusGatewayTimeout},
		{"/retry", http.StatusGatewayTimeout},
		{"/forbidden", http.StatusForbidden},
	} {
		if got := g.get(tt.path).StatusCode; got != tt.want {
			t.Errorf("GET %s: status %d, want %d", tt.path, got, tt.want)
		}
	}
	if got := retryFetches.Load(); got != 2 {
		t.Errorf("/retry was fetched %d times, want 2", got)
	}
}
