package ghost

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestGenerate(t *testing.T) {
	routingConfig := &RoutingConfig{
		Version: 2,
		VHosts: map[string]VHostRouting{
			"api.example.com": {
				Routes: []Route{
					{
						PathMatch: &PathMatch{Type: PathMatchPathPrefix, Value: "/"},
						Service:   "api-service",
						Namespace: "default",
						Port:      8080,
						Weight:    100,
						Priority:  100,
					},
				},
			},
			"web.example.com": {
				Routes: []Route{
					{
						PathMatch: &PathMatch{Type: PathMatchPathPrefix, Value: "/"},
						Service:   "web-service",
						Namespace: "production",
						Port:      80,
						Weight:    50,
						Priority:  100,
					},
				},
			},
		},
		Default: &RoutingRule{
			Service:   "default-backend",
			Namespace: "default",
			Port:      80,
			Weight:    100,
		},
	}

	endpoints := ServiceEndpoints{
		"default/api-service": {
			{IP: "10.0.0.1", Port: 8080},
			{IP: "10.0.0.2", Port: 8080},
		},
		"production/web-service": {
			{IP: "10.1.0.1", Port: 80},
		},
		"default/default-backend": {
			{IP: "10.99.0.1", Port: 80},
		},
	}

	config := Generate(routingConfig, endpoints)

	// Check version
	if config.Version != 2 {
		t.Errorf("expected version 2, got %d", config.Version)
	}

	// Check api.example.com
	apiVhost, ok := config.VHosts["api.example.com"]
	if !ok {
		t.Fatal("api.example.com vhost not found")
	}
	if len(apiVhost.Routes) != 1 {
		t.Fatalf("expected 1 route for api.example.com, got %d", len(apiVhost.Routes))
	}
	if len(apiVhost.Routes[0].BackendGroups) != 1 {
		t.Fatalf("expected 1 backend group for api.example.com, got %d", len(apiVhost.Routes[0].BackendGroups))
	}
	if len(apiVhost.Routes[0].BackendGroups[0].Backends) != 2 {
		t.Errorf("expected 2 backends in group for api.example.com, got %d", len(apiVhost.Routes[0].BackendGroups[0].Backends))
	}

	// Check web.example.com
	webVhost, ok := config.VHosts["web.example.com"]
	if !ok {
		t.Fatal("web.example.com vhost not found")
	}
	if len(webVhost.Routes) != 1 {
		t.Fatalf("expected 1 route for web.example.com, got %d", len(webVhost.Routes))
	}
	if len(webVhost.Routes[0].BackendGroups) != 1 {
		t.Fatalf("expected 1 backend group for web.example.com, got %d", len(webVhost.Routes[0].BackendGroups))
	}
	if webVhost.Routes[0].BackendGroups[0].Weight != 50 {
		t.Errorf("expected weight 50, got %d", webVhost.Routes[0].BackendGroups[0].Weight)
	}
	if len(webVhost.Routes[0].BackendGroups[0].Backends) != 1 {
		t.Errorf("expected 1 backend in group for web.example.com, got %d", len(webVhost.Routes[0].BackendGroups[0].Backends))
	}

	// Check default
	if config.Default == nil {
		t.Fatal("expected default vhost")
	}
	if len(config.Default.Backends) != 1 {
		t.Fatalf("expected 1 default backend group, got %d", len(config.Default.Backends))
	}
	if len(config.Default.Backends[0].Backends) != 1 {
		t.Errorf("expected 1 backend in default group, got %d", len(config.Default.Backends[0].Backends))
	}
}

func TestGenerateExternalProxyPassthrough(t *testing.T) {
	routingConfig := &RoutingConfig{
		Version: 2,
		VHosts: map[string]VHostRouting{
			"media.example.com": {
				Routes: []Route{
					{
						PathMatch: &PathMatch{Type: PathMatchPathPrefix, Value: "/media"},
						Service:   "s3-media",
						Namespace: "web2026",
						Port:      443,
						Weight:    100,
						Priority:  10700,
						ExternalProxy: &ExternalProxy{
							Hostname: "web2026-assets.s3.nl-ams.scw.cloud",
							Port:     443,
							TLS:      true,
						},
					},
				},
			},
		},
	}

	// No EndpointSlices for ExternalName services — chaperone must produce
	// the route anyway, with the ExternalProxy carried through.
	config := Generate(routingConfig, ServiceEndpoints{})

	vhost, ok := config.VHosts["media.example.com"]
	if !ok {
		t.Fatal("media.example.com vhost not found")
	}
	if len(vhost.Routes) != 1 {
		t.Fatalf("expected 1 route, got %d", len(vhost.Routes))
	}
	if len(vhost.Routes[0].BackendGroups) != 1 {
		t.Fatalf("expected 1 backend group, got %d", len(vhost.Routes[0].BackendGroups))
	}
	g := vhost.Routes[0].BackendGroups[0]
	if g.ExternalProxy == nil {
		t.Fatal("expected ExternalProxy set on backend group")
	}
	if g.ExternalProxy.Hostname != "web2026-assets.s3.nl-ams.scw.cloud" {
		t.Errorf("unexpected hostname: %q", g.ExternalProxy.Hostname)
	}
	if g.ExternalProxy.Port != 443 || !g.ExternalProxy.TLS {
		t.Errorf("unexpected ExternalProxy port=%d tls=%v", g.ExternalProxy.Port, g.ExternalProxy.TLS)
	}
	if len(g.Backends) != 0 {
		t.Errorf("expected zero native backends for external proxy group, got %d", len(g.Backends))
	}
}

func TestGenerateNoEndpoints(t *testing.T) {
	routingConfig := &RoutingConfig{
		Version: 2,
		VHosts: map[string]VHostRouting{
			"api.example.com": {
				Routes: []Route{
					{
						PathMatch: &PathMatch{Type: PathMatchPathPrefix, Value: "/api"},
						Service:   "api-service",
						Namespace: "default",
						Port:      8080,
						Weight:    100,
						Priority:  100,
					},
				},
			},
		},
	}

	// No endpoints discovered yet
	endpoints := ServiceEndpoints{}

	config := Generate(routingConfig, endpoints)

	// Verify structure exists
	vhost, ok := config.VHosts["api.example.com"]
	if !ok {
		t.Fatal("api.example.com vhost not found")
	}

	// Routes should be preserved with empty backend groups (ghost returns 500 for these)
	if vhost.Routes == nil {
		t.Error("Routes should be empty array, not nil")
	}
	if len(vhost.Routes) != 1 {
		t.Errorf("expected 1 route (with empty backends), got %d", len(vhost.Routes))
	}
	if len(vhost.Routes) > 0 && len(vhost.Routes[0].BackendGroups) != 1 {
		t.Errorf("expected 1 backend group for route, got %d", len(vhost.Routes[0].BackendGroups))
	}
	if len(vhost.Routes) > 0 && len(vhost.Routes[0].BackendGroups) > 0 && len(vhost.Routes[0].BackendGroups[0].Backends) != 0 {
		t.Errorf("expected 0 backends in group, got %d", len(vhost.Routes[0].BackendGroups[0].Backends))
	}

	// DefaultBackends should be empty array, not nil
	if vhost.DefaultBackends == nil {
		t.Error("DefaultBackends should be empty array, not nil")
	}
	if len(vhost.DefaultBackends) != 0 {
		t.Errorf("expected 0 default backend groups, got %d", len(vhost.DefaultBackends))
	}

	// Marshal to JSON and verify it produces [] not null
	jsonData, err := json.Marshal(config)
	if err != nil {
		t.Fatalf("failed to marshal config: %v", err)
	}

	// Parse back to map to check raw JSON values
	var rawConfig map[string]interface{}
	if err := json.Unmarshal(jsonData, &rawConfig); err != nil {
		t.Fatalf("failed to parse marshaled config: %v", err)
	}

	vhosts, ok := rawConfig["vhosts"].(map[string]interface{})
	if !ok {
		t.Fatal("vhosts not found in JSON")
	}

	apiVhost, ok := vhosts["api.example.com"].(map[string]interface{})
	if !ok {
		t.Fatal("api.example.com not found in vhosts")
	}

	// Check that routes is an array (slice), not nil
	routes, ok := apiVhost["routes"].([]interface{})
	if !ok {
		t.Errorf("routes is not an array in JSON, got type %T: %v", apiVhost["routes"], apiVhost["routes"])
	} else if routes == nil {
		t.Error("routes should be empty array [], not null")
	}
}

func TestGenerateDefaultWeight(t *testing.T) {
	routingConfig := &RoutingConfig{
		Version: 2,
		VHosts: map[string]VHostRouting{
			"api.example.com": {
				Routes: []Route{
					{
						PathMatch: &PathMatch{Type: PathMatchPathPrefix, Value: "/"},
						Service:   "api-service",
						Namespace: "default",
						Port:      8080,
						Weight:    0, // no weight specified
						Priority:  100,
					},
				},
			},
		},
	}

	endpoints := ServiceEndpoints{
		"default/api-service": {
			{IP: "10.0.0.1", Port: 8080},
		},
	}

	config := Generate(routingConfig, endpoints)

	apiVhost := config.VHosts["api.example.com"]
	if len(apiVhost.Routes) != 1 {
		t.Fatalf("expected 1 route, got %d", len(apiVhost.Routes))
	}
	if len(apiVhost.Routes[0].BackendGroups) != 1 {
		t.Fatalf("expected 1 backend group, got %d", len(apiVhost.Routes[0].BackendGroups))
	}
	// weight=0 should pass through as-is (no conversion)
	if apiVhost.Routes[0].BackendGroups[0].Weight != 0 {
		t.Errorf("expected weight 0 (pass-through), got %d", apiVhost.Routes[0].BackendGroups[0].Weight)
	}
}

func TestServiceKey(t *testing.T) {
	key := ServiceKey("my-namespace", "my-service")
	expected := "my-namespace/my-service"
	if key != expected {
		t.Errorf("expected %q, got %q", expected, key)
	}
}

func TestGenerateRoutingConfig(t *testing.T) {
	routesByHost := map[string][]Route{
		"api.example.com": {
			{
				PathMatch: &PathMatch{Type: PathMatchPathPrefix, Value: "/api"},
				Service:   "api-service",
				Namespace: "default",
				Port:      8080,
				Weight:    100,
				Priority:  100,
			},
		},
		"web.example.com": {
			{
				PathMatch: &PathMatch{Type: PathMatchPathPrefix, Value: "/"},
				Service:   "web-service",
				Namespace: "production",
				Port:      80,
				Weight:    50,
				Priority:  100,
			},
		},
	}

	defaultBackend := &RoutingRule{
		Service:   "default-backend",
		Namespace: "default",
		Port:      80,
		Weight:    100,
	}

	config := GenerateRoutingConfig(routesByHost, defaultBackend)

	if config.Version != 2 {
		t.Errorf("expected version 2, got %d", config.Version)
	}

	if len(config.VHosts) != 2 {
		t.Errorf("expected 2 vhosts, got %d", len(config.VHosts))
	}

	apiVhost, ok := config.VHosts["api.example.com"]
	if !ok {
		t.Fatal("api.example.com not found")
	}
	if len(apiVhost.Routes) != 1 {
		t.Fatalf("expected 1 route, got %d", len(apiVhost.Routes))
	}
	if apiVhost.Routes[0].Service != "api-service" {
		t.Errorf("expected api-service, got %s", apiVhost.Routes[0].Service)
	}

	if config.Default == nil {
		t.Fatal("expected default rule")
	}
	if config.Default.Service != "default-backend" {
		t.Errorf("expected default-backend, got %s", config.Default.Service)
	}
}

func TestGenerateRoutingConfigNoDefault(t *testing.T) {
	routesByHost := map[string][]Route{
		"api.example.com": {
			{
				PathMatch: &PathMatch{Type: PathMatchPathPrefix, Value: "/"},
				Service:   "api-service",
				Namespace: "default",
				Port:      8080,
				Weight:    100,
				Priority:  100,
			},
		},
	}

	config := GenerateRoutingConfig(routesByHost, nil)

	if config.Default != nil {
		t.Error("expected no default rule")
	}
}

func TestRouteToBackendGroupMultiPort(t *testing.T) {
	// Multi-port service: endpoints contain entries for both ports
	endpoints := ServiceEndpoints{
		"default/multi-port-svc": {
			{IP: "10.0.0.1", Port: 8080},
			{IP: "10.0.0.1", Port: 9090},
			{IP: "10.0.0.2", Port: 8080},
			{IP: "10.0.0.2", Port: 9090},
		},
	}

	// Route targeting port 8080
	route8080 := Route{
		Service:   "multi-port-svc",
		Namespace: "default",
		Port:      8080,
		Weight:    100,
	}

	group := routeToBackendGroup(route8080, endpoints)
	if len(group.Backends) != 2 {
		t.Fatalf("expected 2 backends for port 8080, got %d", len(group.Backends))
	}
	if group.Weight != 100 {
		t.Errorf("expected weight 100, got %d", group.Weight)
	}
	for _, b := range group.Backends {
		if b.Port != 8080 {
			t.Errorf("expected all backends on port 8080, got port %d", b.Port)
		}
	}

	// Route targeting port 9090
	route9090 := Route{
		Service:   "multi-port-svc",
		Namespace: "default",
		Port:      9090,
		Weight:    50,
	}

	group = routeToBackendGroup(route9090, endpoints)
	if len(group.Backends) != 2 {
		t.Fatalf("expected 2 backends for port 9090, got %d", len(group.Backends))
	}
	if group.Weight != 50 {
		t.Errorf("expected weight 50, got %d", group.Weight)
	}
	for _, b := range group.Backends {
		if b.Port != 9090 {
			t.Errorf("expected all backends on port 9090, got port %d", b.Port)
		}
	}
}

// TestRouteToBackendGroupNamedPort verifies that when a route uses a named target port
// (Port=0, PortName="http"), only endpoints with matching port names are included.
// This is the fix for the bug where multi-port services with named target ports
// would include all ports (e.g., both 80 and 443) instead of just the matching one.
func TestRouteToBackendGroupNamedPort(t *testing.T) {
	// Service has both "http" (port 80) and "https" (port 443) endpoints
	endpoints := ServiceEndpoints{
		"default/multi-port-svc": {
			{IP: "10.0.0.1", Port: 80, PortName: "http"},
			{IP: "10.0.0.1", Port: 443, PortName: "https"},
			{IP: "10.0.0.2", Port: 80, PortName: "http"},
			{IP: "10.0.0.2", Port: 443, PortName: "https"},
		},
	}

	// Route targeting the "http" named port (Port=0 because operator couldn't resolve named targetPort)
	route := Route{
		Service:   "multi-port-svc",
		Namespace: "default",
		Port:      0,
		PortName:  "http",
		Weight:    1,
	}

	group := routeToBackendGroup(route, endpoints)
	if len(group.Backends) != 2 {
		t.Fatalf("expected 2 backends for named port 'http', got %d", len(group.Backends))
	}
	for _, b := range group.Backends {
		if b.Port != 80 {
			t.Errorf("expected all backends on port 80, got port %d", b.Port)
		}
	}

	// Route targeting the "https" named port
	routeHTTPS := Route{
		Service:   "multi-port-svc",
		Namespace: "default",
		Port:      0,
		PortName:  "https",
		Weight:    1,
	}

	group = routeToBackendGroup(routeHTTPS, endpoints)
	if len(group.Backends) != 2 {
		t.Fatalf("expected 2 backends for named port 'https', got %d", len(group.Backends))
	}
	for _, b := range group.Backends {
		if b.Port != 443 {
			t.Errorf("expected all backends on port 443, got port %d", b.Port)
		}
	}
}

// TestMethodMatchingConformancePipeline simulates the full pipeline for the
// HTTPRouteMethodMatching conformance test. It verifies that the ghost.json
// produced by the operator→chaperone pipeline contains correct priorities
// so that PathPrefix /path5 (priority 10600) outranks method PATCH (priority 5000).
func TestMethodMatchingConformancePipeline(t *testing.T) {
	ns := "gateway-conformance-infra"

	// Simulate the method-matching HTTPRoute rules as Route objects
	// (output of vcl.CollectHTTPRouteBackends)
	patchMethod := "PATCH"
	postMethod := "POST"
	getMethod := "GET"
	putMethod := "PUT"
	deleteMethod := "DELETE"

	routes := []Route{
		// Rule 0: method POST -> v1
		{Hostname: "*", Method: &postMethod, Service: "infra-backend-v1", Namespace: ns, Port: 8080, Weight: 100, Priority: 5000, RuleIndex: 0},
		// Rule 1: method GET -> v2
		{Hostname: "*", Method: &getMethod, Service: "infra-backend-v2", Namespace: ns, Port: 8080, Weight: 100, Priority: 5000, RuleIndex: 1},
		// Rule 2: PathPrefix /path1 + method GET -> v1
		{Hostname: "*", PathMatch: &PathMatch{Type: PathMatchPathPrefix, Value: "/path1"}, Method: &getMethod, Service: "infra-backend-v1", Namespace: ns, Port: 8080, Weight: 100, Priority: 15600, RuleIndex: 2},
		// Rule 3: method PUT + header version=one -> v2
		{Hostname: "*", Method: &putMethod, Headers: []HeaderMatch{{Name: "version", Value: "one", Type: MatchTypeExact}}, Service: "infra-backend-v2", Namespace: ns, Port: 8080, Weight: 100, Priority: 5200, RuleIndex: 3},
		// Rule 4: PathPrefix /path2 + method POST + header version=two -> v3
		{Hostname: "*", PathMatch: &PathMatch{Type: PathMatchPathPrefix, Value: "/path2"}, Method: &postMethod, Headers: []HeaderMatch{{Name: "version", Value: "two", Type: MatchTypeExact}}, Service: "infra-backend-v3", Namespace: ns, Port: 8080, Weight: 100, Priority: 15800, RuleIndex: 4},
		// Rule 5 match 0: PathPrefix /path3 + method PATCH -> v1
		{Hostname: "*", PathMatch: &PathMatch{Type: PathMatchPathPrefix, Value: "/path3"}, Method: &patchMethod, Service: "infra-backend-v1", Namespace: ns, Port: 8080, Weight: 100, Priority: 15600, RuleIndex: 5},
		// Rule 5 match 1: PathPrefix /path4 + method DELETE + header version=three -> v1
		{Hostname: "*", PathMatch: &PathMatch{Type: PathMatchPathPrefix, Value: "/path4"}, Method: &deleteMethod, Headers: []HeaderMatch{{Name: "version", Value: "three", Type: MatchTypeExact}}, Service: "infra-backend-v1", Namespace: ns, Port: 8080, Weight: 100, Priority: 15800, RuleIndex: 5},
		// Rule 6: PathPrefix /path5 (NO method) -> v1 (priority 10600)
		{Hostname: "*", PathMatch: &PathMatch{Type: PathMatchPathPrefix, Value: "/path5"}, Service: "infra-backend-v1", Namespace: ns, Port: 8080, Weight: 100, Priority: 10600, RuleIndex: 6},
		// Rule 7: method PATCH (NO path) -> v2 (priority 5000)
		{Hostname: "*", Method: &patchMethod, Service: "infra-backend-v2", Namespace: ns, Port: 8080, Weight: 100, Priority: 5000, RuleIndex: 7},
		// Rule 8: header version=four -> v3
		{Hostname: "*", Headers: []HeaderMatch{{Name: "version", Value: "four", Type: MatchTypeExact}}, Service: "infra-backend-v3", Namespace: ns, Port: 8080, Weight: 100, Priority: 200, RuleIndex: 8},
	}

	// Group by hostname
	routesByHost := map[string][]Route{
		"*": routes,
	}

	// Generate routing config
	routingConfig := GenerateRoutingConfig(routesByHost, nil)

	// Simulate endpoints for all three backends
	endpoints := ServiceEndpoints{
		ns + "/infra-backend-v1": {{IP: "10.0.0.1", Port: 8080}},
		ns + "/infra-backend-v2": {{IP: "10.0.0.2", Port: 8080}},
		ns + "/infra-backend-v3": {{IP: "10.0.0.3", Port: 8080}},
	}

	// Generate ghost.json (this is what the chaperone does)
	ghostConfig := Generate(routingConfig, endpoints)

	// Check that the * vhost exists
	vhost, ok := ghostConfig.VHosts["*"]
	if !ok {
		t.Fatal("expected * vhost in ghost config")
	}

	// Find the PathPrefix /path5 route and the method PATCH route
	var pathRoute, methodRoute *RouteBackends
	for i := range vhost.Routes {
		r := &vhost.Routes[i]
		if r.PathMatch != nil && r.PathMatch.Value == "/path5" && r.Method == nil {
			pathRoute = r
		}
		if r.PathMatch == nil && r.Method != nil && *r.Method == "PATCH" {
			methodRoute = r
		}
	}

	if pathRoute == nil {
		t.Fatal("PathPrefix /path5 route not found in ghost config")
	}
	if methodRoute == nil {
		t.Fatal("method PATCH route not found in ghost config")
	}

	// THE KEY CHECK: PathPrefix /path5 must have higher priority than method PATCH
	if pathRoute.Priority <= methodRoute.Priority {
		t.Errorf("PathPrefix /path5 (priority %d) must outrank method PATCH (priority %d)",
			pathRoute.Priority, methodRoute.Priority)
	}

	t.Logf("PathPrefix /path5: priority=%d, ruleIndex=%d, backendGroups=%d",
		pathRoute.Priority, pathRoute.RuleIndex, len(pathRoute.BackendGroups))
	t.Logf("method PATCH: priority=%d, ruleIndex=%d, backendGroups=%d",
		methodRoute.Priority, methodRoute.RuleIndex, len(methodRoute.BackendGroups))

	// Also verify the route has backend groups with backends (not empty)
	if len(pathRoute.BackendGroups) == 0 {
		t.Error("PathPrefix /path5 route has no backend groups - ghost would return 500")
	}
	if len(pathRoute.BackendGroups) > 0 && len(pathRoute.BackendGroups[0].Backends) == 0 {
		t.Error("PathPrefix /path5 route has empty backend group - ghost would return 500")
	}
	if len(pathRoute.BackendGroups) > 0 && len(pathRoute.BackendGroups[0].Backends) > 0 && pathRoute.BackendGroups[0].Backends[0].Address != "10.0.0.1" {
		t.Errorf("PathPrefix /path5 should route to v1 (10.0.0.1), got %s", pathRoute.BackendGroups[0].Backends[0].Address)
	}

	// Verify ghost.json serialization round-trip preserves priorities
	jsonData, err := json.MarshalIndent(ghostConfig, "", "  ")
	if err != nil {
		t.Fatalf("failed to marshal ghost config: %v", err)
	}

	// Parse back
	parsed, err := ParseConfig(jsonData)
	if err != nil {
		t.Fatalf("failed to parse ghost config: %v", err)
	}

	parsedVhost := parsed.VHosts["*"]
	var parsedPathRoute, parsedMethodRoute *RouteBackends
	for i := range parsedVhost.Routes {
		r := &parsedVhost.Routes[i]
		if r.PathMatch != nil && r.PathMatch.Value == "/path5" && r.Method == nil {
			parsedPathRoute = r
		}
		if r.PathMatch == nil && r.Method != nil && *r.Method == "PATCH" {
			parsedMethodRoute = r
		}
	}

	if parsedPathRoute == nil {
		t.Fatal("PathPrefix /path5 route lost during JSON round-trip")
	}
	if parsedMethodRoute == nil {
		t.Fatal("method PATCH route lost during JSON round-trip")
	}
	if parsedPathRoute.Priority <= parsedMethodRoute.Priority {
		t.Errorf("after round-trip: PathPrefix /path5 (priority %d) must outrank method PATCH (priority %d)",
			parsedPathRoute.Priority, parsedMethodRoute.Priority)
	}
}

func TestBackendTLSPropagation(t *testing.T) {
	tls := &BackendTLS{Hostname: "api.internal.example.com"}

	routingConfig := &RoutingConfig{
		Version: 2,
		VHosts: map[string]VHostRouting{
			"api.example.com": {
				Routes: []Route{
					{
						PathMatch:  &PathMatch{Type: PathMatchPathPrefix, Value: "/"},
						Service:    "api-service",
						Namespace:  "default",
						Port:       8080,
						Weight:     100,
						Priority:   100,
						BackendTLS: tls,
					},
					{
						PathMatch: &PathMatch{Type: PathMatchPathPrefix, Value: "/public"},
						Service:   "public-service",
						Namespace: "default",
						Port:      80,
						Weight:    100,
						Priority:  200,
					},
				},
			},
		},
	}

	endpoints := ServiceEndpoints{
		"default/api-service":    {{IP: "10.0.0.1", Port: 8080}},
		"default/public-service": {{IP: "10.0.0.2", Port: 80}},
	}

	config := Generate(routingConfig, endpoints)

	vhost, ok := config.VHosts["api.example.com"]
	if !ok {
		t.Fatal("missing vhost api.example.com")
	}

	// Find routes and verify TLS propagation
	var tlsRoute, plainRoute *RouteBackends
	for i := range vhost.Routes {
		r := &vhost.Routes[i]
		if r.PathMatch != nil && r.PathMatch.Value == "/" {
			tlsRoute = r
		} else if r.PathMatch != nil && r.PathMatch.Value == "/public" {
			plainRoute = r
		}
	}

	if tlsRoute == nil {
		t.Fatal("missing TLS route")
	}
	if len(tlsRoute.BackendGroups) != 1 {
		t.Fatalf("expected 1 backend group, got %d", len(tlsRoute.BackendGroups))
	}
	if tlsRoute.BackendGroups[0].BackendTLS == nil {
		t.Fatal("BackendTLS not propagated to BackendGroup")
	}
	if tlsRoute.BackendGroups[0].BackendTLS.Hostname != "api.internal.example.com" {
		t.Errorf("unexpected hostname: %s", tlsRoute.BackendGroups[0].BackendTLS.Hostname)
	}

	if plainRoute == nil {
		t.Fatal("missing plain route")
	}
	if len(plainRoute.BackendGroups) != 1 {
		t.Fatalf("expected 1 backend group, got %d", len(plainRoute.BackendGroups))
	}
	if plainRoute.BackendGroups[0].BackendTLS != nil {
		t.Error("plain route should not have BackendTLS")
	}
}

func TestBackendTLSMergesIntoWeightedGroups(t *testing.T) {
	// M-10: Two backends in the same rule with identical match criteria — one with
	// a BackendTLSPolicy, one without — must merge into ONE route carrying two
	// weighted backend groups. Each group keeps its own BackendTLS. BackendTLS must
	// NOT be part of the merge key, otherwise the weighted split silently collapses
	// (ghost returns the first matching route) and output order is nondeterministic.
	routingConfig := &RoutingConfig{
		Version: 2,
		VHosts: map[string]VHostRouting{
			"api.example.com": {
				Routes: []Route{
					{
						PathMatch:  &PathMatch{Type: PathMatchPathPrefix, Value: "/"},
						Service:    "tls-service",
						Namespace:  "default",
						Port:       8443,
						Weight:     90,
						Priority:   100,
						BackendTLS: &BackendTLS{Hostname: "internal.example.com"},
					},
					{
						PathMatch: &PathMatch{Type: PathMatchPathPrefix, Value: "/"},
						Service:   "plain-service",
						Namespace: "default",
						Port:      8080,
						Weight:    10,
						Priority:  100,
					},
				},
			},
		},
	}

	endpoints := ServiceEndpoints{
		"default/tls-service":   {{IP: "10.0.0.1", Port: 8443}},
		"default/plain-service": {{IP: "10.0.0.2", Port: 8080}},
	}

	config := Generate(routingConfig, endpoints)
	vhost := config.VHosts["api.example.com"]

	// Backends with identical match criteria must merge into a single route.
	if len(vhost.Routes) != 1 {
		t.Fatalf("expected 1 merged route, got %d", len(vhost.Routes))
	}

	route := vhost.Routes[0]
	if len(route.BackendGroups) != 2 {
		t.Fatalf("expected 2 weighted backend groups, got %d", len(route.BackendGroups))
	}

	// Verify both weights are preserved and TLS is attached to the correct group.
	var tlsGroups, plainGroups int
	weights := map[int]bool{}
	for _, g := range route.BackendGroups {
		weights[g.Weight] = true
		if g.BackendTLS != nil {
			tlsGroups++
			if g.BackendTLS.Hostname != "internal.example.com" {
				t.Errorf("unexpected TLS hostname: %s", g.BackendTLS.Hostname)
			}
			if g.Weight != 90 {
				t.Errorf("TLS group expected weight 90, got %d", g.Weight)
			}
		} else {
			plainGroups++
			if g.Weight != 10 {
				t.Errorf("plain group expected weight 10, got %d", g.Weight)
			}
		}
	}
	if tlsGroups != 1 || plainGroups != 1 {
		t.Errorf("expected 1 TLS group and 1 plain group, got %d/%d", tlsGroups, plainGroups)
	}
	if !weights[90] || !weights[10] {
		t.Errorf("expected weights {90,10}, got %v", weights)
	}
}

func TestGenerateVCLSlot(t *testing.T) {
	slot := 7
	routingConfig := &RoutingConfig{
		Version: 2,
		VHosts: map[string]VHostRouting{
			"api.example.com": {
				Routes: []Route{
					{
						PathMatch: &PathMatch{Type: PathMatchExact, Value: "/a"},
						Service:   "svc", Namespace: "default", Port: 80, Weight: 100,
						Priority: 100, VCLSlot: &slot,
					},
					{
						PathMatch: &PathMatch{Type: PathMatchExact, Value: "/b"},
						Service:   "svc", Namespace: "default", Port: 80, Weight: 100,
						Priority: 100,
					},
				},
			},
		},
	}
	config := Generate(routingConfig, ServiceEndpoints{})
	routes := config.VHosts["api.example.com"].Routes
	if len(routes) != 2 {
		t.Fatalf("expected 2 routes, got %d", len(routes))
	}
	for _, r := range routes {
		data, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		switch r.PathMatch.Value {
		case "/a":
			if r.VCLSlot == nil || *r.VCLSlot != 7 {
				t.Errorf("/a: expected vcl_slot 7, got %v", r.VCLSlot)
			}
			if !strings.Contains(string(data), `"vcl_slot":7`) {
				t.Errorf("/a: vcl_slot missing from JSON: %s", data)
			}
		case "/b":
			if r.VCLSlot != nil {
				t.Errorf("/b: expected nil vcl_slot, got %d", *r.VCLSlot)
			}
			if strings.Contains(string(data), "vcl_slot") {
				t.Errorf("/b: vcl_slot should be omitted: %s", data)
			}
		}
	}
}

func TestGenerateBackendTimeoutPassthrough(t *testing.T) {
	// Two backendRefs in the same rule (identical match criteria and rule index)
	// must merge into ONE route with two weighted groups, carrying the timeout.
	routingConfig := &RoutingConfig{
		Version: 2,
		VHosts: map[string]VHostRouting{
			"api.example.com": {
				Routes: []Route{
					{
						PathMatch:        &PathMatch{Type: PathMatchPathPrefix, Value: "/timed"},
						Service:          "api-v1",
						Namespace:        "default",
						Port:             8080,
						Weight:           50,
						Priority:         10300,
						BackendTimeoutMs: 500,
					},
					{
						PathMatch:        &PathMatch{Type: PathMatchPathPrefix, Value: "/timed"},
						Service:          "api-v2",
						Namespace:        "default",
						Port:             8080,
						Weight:           50,
						Priority:         10300,
						BackendTimeoutMs: 500,
					},
					{
						PathMatch: &PathMatch{Type: PathMatchPathPrefix, Value: "/untimed"},
						Service:   "api-v1",
						Namespace: "default",
						Port:      8080,
						Weight:    100,
						Priority:  10300,
					},
				},
			},
		},
	}

	endpoints := ServiceEndpoints{
		"default/api-v1": {{IP: "10.0.0.1", Port: 8080}},
		"default/api-v2": {{IP: "10.0.0.2", Port: 8080}},
	}

	config := Generate(routingConfig, endpoints)

	byPath := make(map[string]RouteBackends)
	for _, r := range config.VHosts["api.example.com"].Routes {
		byPath[r.PathMatch.Value] = r
	}
	if len(byPath) != 2 {
		t.Fatalf("expected 2 merged routes, got %d", len(byPath))
	}

	timed := byPath["/timed"]
	if timed.BackendTimeoutMs != 500 {
		t.Errorf("/timed: BackendTimeoutMs = %d, want 500", timed.BackendTimeoutMs)
	}
	if len(timed.BackendGroups) != 2 {
		t.Errorf("/timed: expected 2 weighted groups, got %d", len(timed.BackendGroups))
	}
	if got := byPath["/untimed"].BackendTimeoutMs; got != 0 {
		t.Errorf("/untimed: BackendTimeoutMs = %d, want 0", got)
	}
}

// TestGenerateCachePolicies checks that a policy shared by several routes is
// carried once, by name, from routing.json to ghost.json.
func TestGenerateCachePolicies(t *testing.T) {
	routing, err := ParseRoutingConfig([]byte(`{
		"version": 2,
		"cache_policies": {"default/shared": {"default_ttl_seconds": 60, "grace_seconds": 0}},
		"vhosts": {"example.com": {"routes": [
			{"service": "a", "namespace": "default", "port": 80, "weight": 1, "priority": 2, "cache_policy": "default/shared"},
			{"service": "b", "namespace": "default", "port": 80, "weight": 1, "priority": 1, "cache_policy": "default/shared"}
		]}}
	}`))
	if err != nil {
		t.Fatalf("ParseRoutingConfig: %v", err)
	}

	config := Generate(routing, ServiceEndpoints{})

	if len(config.CachePolicies) != 1 {
		t.Fatalf("len(CachePolicies) = %d, want 1", len(config.CachePolicies))
	}
	cp := config.CachePolicies["default/shared"]
	if cp == nil || cp.DefaultTTLSeconds == nil || *cp.DefaultTTLSeconds != 60 || cp.GraceSeconds == nil || *cp.GraceSeconds != 0 {
		t.Errorf("CachePolicies[default/shared] = %+v", cp)
	}
	routes := config.VHosts["example.com"].Routes
	if len(routes) != 2 {
		t.Fatalf("len(routes) = %d, want 2", len(routes))
	}
	for _, r := range routes {
		if r.CachePolicy != "default/shared" {
			t.Errorf("route priority %d: CachePolicy = %q, want default/shared", r.Priority, r.CachePolicy)
		}
	}
}
