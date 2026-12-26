package vcl

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/varnish/gateway/internal/ghost"
)

// TestBan sends the chaperone's BAN request to a real varnishd: a match is
// dropped from the cache, other objects stay, and a bad regex is an error.
func TestBan(t *testing.T) {
	ttl := 60
	policy := &ghost.CachePolicy{ForcedTTLSeconds: &ttl}
	g := startCacheGateway(t, "vcl 4.1;\n", func(w http.ResponseWriter, r *http.Request) {},
		map[string]*ghost.CachePolicy{"/a/1": policy, "/b/1": policy})

	ban := func(host, pattern string) *http.Response {
		t.Helper()
		req, err := http.NewRequest("BAN", g.base+pattern, nil)
		if err != nil {
			t.Fatalf("http.NewRequest(BAN %s): %v", pattern, err)
		}
		req.Host = host
		resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
		if err != nil {
			t.Fatalf("BAN %s: %v", pattern, err)
		}
		resp.Body.Close()
		return resp
	}
	// Two transaction IDs in X-Varnish mean a cache hit.
	hit := func(path string) bool {
		t.Helper()
		return len(strings.Fields(g.get(path).Header.Get("X-Varnish"))) == 2
	}
	wantHit := func(path string, want bool) {
		t.Helper()
		if got := hit(path); got != want {
			t.Errorf("GET %s: cache hit = %v, want %v", path, got, want)
		}
	}

	for _, path := range []string{"/a/1", "/b/1"} {
		wantHit(path, false)
		wantHit(path, true)
	}

	if resp := ban("other.example.com", "/a/.*"); resp.StatusCode != http.StatusOK {
		t.Errorf("BAN for another host: %s", resp.Status)
	}
	wantHit("/a/1", true)

	if resp := ban(cacheTestHost, "/a/("); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("BAN with an invalid regex: %s, want 400", resp.Status)
	}
	wantHit("/a/1", true)

	if resp := ban(cacheTestHost, "/a/.*"); resp.StatusCode != http.StatusOK {
		t.Errorf("BAN: %s", resp.Status)
	}
	wantHit("/a/1", false)
	wantHit("/b/1", true)
}
