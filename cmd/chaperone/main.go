package main

import (
	"context"
	"crypto/subtle"
	_ "embed"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"net/http/pprof"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/go-logr/logr"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"github.com/varnish/gateway/internal/dashboard"
	"github.com/varnish/gateway/internal/ghost"
	"github.com/varnish/gateway/internal/invalidation"
	"github.com/varnish/gateway/internal/k8sutil"
	"github.com/varnish/gateway/internal/logging"
	vtls "github.com/varnish/gateway/internal/tls"
	"github.com/varnish/gateway/internal/varnishadm"
	"github.com/varnish/gateway/internal/varnishstat"
	"github.com/varnish/gateway/internal/vcl"
	"github.com/varnish/gateway/internal/vrun"
	"golang.org/x/sync/errgroup"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/klog/v2"
)

//go:embed .version
var version string

// Config holds the chaperone configuration from environment variables
type Config struct {
	// Varnish process management
	WorkDir    string // working directory for secrets, etc.
	VarnishDir string // varnish working directory (-n flag)
	AdminPort  int    // varnishadm port

	// Varnish runtime configuration
	VarnishHTTPAddr   string   // varnish HTTP address for ghost reload (e.g., "localhost:80")
	VarnishListen     []string // -a arguments for varnishd
	VarnishStorage    []string // -s arguments for varnishd
	VarnishdExtraArgs []string // additional command-line arguments for varnishd

	// Ghost configuration
	GhostConfigPath string // path to write ghost.json

	// Kubernetes
	Namespace     string // kubernetes namespace to watch
	ConfigMapName string // name of ConfigMap containing routing.json and main.vcl

	// RouteVCLConfigMapName is the ConfigMap with per-HTTPRoute VCL documents
	// and their slot manifest (empty = never watched).
	RouteVCLConfigMapName string

	// Route VCL compile throttle (token bucket on vcl.inline of route VCLs;
	// the master and the placeholder are never throttled). Rate is compiles
	// per second, 0 disables it.
	RouteVCLCompileRate  float64
	RouteVCLCompileBurst int

	// TLS configuration
	TLSCertDir string   // path to TLS cert directory (empty = no TLS)
	TLSListen  []string // -a arguments for HTTPS (e.g., "https=:8443,https")

	// Health endpoint
	HealthAddr string // address for health endpoint (pod interface; kubelet probes it)

	// Debug endpoint (pprof + backend.list). Bound to loopback only; reached
	// via kubectl port-forward. kubelet does not need it.
	DebugAddr string

	// DrainToken is the shared secret required (via the X-Drain-Token header)
	// to invoke /drain. Empty disables the endpoint entirely.
	DrainToken string

	// Dashboard (optional, empty = disabled)
	DashboardAddr string // address for dashboard UI

	// Cache invalidation
	GatewayName string // name of the gateway (empty = skip invalidation watcher)
	PodName     string // this pod's name (from downward API)
}

func loadConfig() (*Config, error) {
	adminPort, err := strconv.Atoi(getEnvOrDefault("VARNISH_ADMIN_PORT", "6082"))
	if err != nil {
		return nil, fmt.Errorf("invalid VARNISH_ADMIN_PORT: %w", err)
	}

	cfg := &Config{
		WorkDir:           getEnvOrDefault("WORK_DIR", "/var/run/varnish"),
		VarnishDir:        getEnvOrDefault("VARNISH_DIR", ""), // empty means use varnish default
		AdminPort:         adminPort,
		VarnishHTTPAddr:   getEnvOrDefault("VARNISH_HTTP_ADDR", "localhost:1969"),
		VarnishListen:     parseList(getEnvOrDefault("VARNISH_LISTEN", "http=:80")),
		VarnishStorage:    parseList(getEnvOrDefault("VARNISH_STORAGE", "malloc,256m")),
		VarnishdExtraArgs: parseList(os.Getenv("VARNISHD_EXTRA_ARGS")), // no default, optional
		GhostConfigPath:   getEnvOrDefault("GHOST_CONFIG_PATH", "/var/run/varnish/ghost.json"),
		Namespace:         getEnvOrDefault("NAMESPACE", "default"),
		ConfigMapName:     getEnvOrDefault("CONFIGMAP_NAME", "gateway-vcl"),
		TLSCertDir:        os.Getenv("TLS_CERT_DIR"),                  // empty by default
		TLSListen:         parseList(os.Getenv("VARNISH_TLS_LISTEN")), // empty by default
		HealthAddr:        getEnvOrDefault("HEALTH_ADDR", ":8080"),
		DebugAddr:         getEnvOrDefault("DEBUG_ADDR", "127.0.0.1:6060"),
		DrainToken:        os.Getenv("DRAIN_TOKEN"),    // empty = /drain disabled
		DashboardAddr:     os.Getenv("DASHBOARD_ADDR"), // empty = disabled
		GatewayName:       os.Getenv("GATEWAY_NAME"),
		PodName:           os.Getenv("POD_NAME"),
	}

	cfg.RouteVCLConfigMapName = os.Getenv("ROUTE_VCL_CONFIGMAP_NAME")
	if cfg.RouteVCLConfigMapName == "" && cfg.GatewayName != "" {
		cfg.RouteVCLConfigMapName = cfg.GatewayName + vcl.RouteVCLConfigMapSuffix
	}

	cfg.RouteVCLCompileRate = vcl.DefaultRouteVCLCompileRate
	if v := os.Getenv("ROUTE_VCL_COMPILE_RATE"); v != "" {
		cfg.RouteVCLCompileRate, err = strconv.ParseFloat(v, 64)
		if err != nil || cfg.RouteVCLCompileRate < 0 || math.IsNaN(cfg.RouteVCLCompileRate) || math.IsInf(cfg.RouteVCLCompileRate, 0) {
			return nil, fmt.Errorf("invalid ROUTE_VCL_COMPILE_RATE %q: want a number >= 0", v)
		}
	}
	cfg.RouteVCLCompileBurst = vcl.DefaultRouteVCLCompileBurst
	if v := os.Getenv("ROUTE_VCL_COMPILE_BURST"); v != "" {
		cfg.RouteVCLCompileBurst, err = strconv.Atoi(v)
		if err != nil || cfg.RouteVCLCompileBurst < 0 {
			return nil, fmt.Errorf("invalid ROUTE_VCL_COMPILE_BURST %q: want an integer >= 0", v)
		}
	}

	return cfg, nil
}

func getEnvOrDefault(key, defaultVal string) string {
	if val := os.Getenv(key); val != "" {
		return val
	}
	return defaultVal
}

// parseList parses a semicolon-separated list, trimming whitespace.
func parseList(s string) []string {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ";")
	result := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			result = append(result, p)
		}
	}
	return result
}

const useJSONLogging = false // set to true for production/k8s

func configureLogger() {
	raw := os.Getenv("LOG_LEVEL")
	level, ok := logging.ParseLevel(raw)
	var handler slog.Handler
	opts := &slog.HandlerOptions{
		Level: level,
	}
	if useJSONLogging {
		handler = slog.NewJSONHandler(os.Stderr, opts)
	} else {
		handler = slog.NewTextHandler(os.Stderr, opts)
	}
	slog.SetDefault(slog.New(handler))

	// Redirect klog (used by Kubernetes client libraries) to slog
	klog.SetLogger(logr.FromSlogHandler(handler))

	if !ok {
		slog.Warn("unrecognized LOG_LEVEL, defaulting to info", "value", raw)
	}
	slog.Debug("log level configured", "level", level.String())
}

func main() {
	configureLogger()
	if err := run(); err != nil {
		slog.Error("chaperone failed", "error", err)
		os.Exit(1)
	}
}

func run() error {
	slog.Info("chaperone starting", "version", strings.TrimSpace(version))

	// Load configuration from environment
	cfg, err := loadConfig()
	if err != nil {
		return fmt.Errorf("loadConfig: %w", err)
	}

	slog.Debug("configuration loaded",
		"workDir", cfg.WorkDir,
		"varnishDir", cfg.VarnishDir,
		"adminPort", cfg.AdminPort,
		"varnishHTTPAddr", cfg.VarnishHTTPAddr,
		"ghostConfigPath", cfg.GhostConfigPath,
		"namespace", cfg.Namespace,
		"configMapName", cfg.ConfigMapName,
		"routeVCLConfigMapName", cfg.RouteVCLConfigMapName,
	)

	// Create Kubernetes client - try in-cluster first, fall back to kubeconfig
	k8sConfig, err := rest.InClusterConfig()
	if err != nil {
		slog.Info("not running in-cluster, using kubeconfig")
		k8sConfig, err = clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
			clientcmd.NewDefaultClientConfigLoadingRules(),
			&clientcmd.ConfigOverrides{},
		).ClientConfig()
		if err != nil {
			return fmt.Errorf("clientcmd.ClientConfig: %w", err)
		}
	}

	k8sutil.WrapTransportForSlowRequests(k8sConfig, slog.Default())

	k8sClient, err := kubernetes.NewForConfig(k8sConfig)
	if err != nil {
		return fmt.Errorf("kubernetes.NewForConfig: %w", err)
	}

	dynClient, err := dynamic.NewForConfig(k8sConfig)
	if err != nil {
		return fmt.Errorf("dynamic.NewForConfig: %w", err)
	}

	// Dashboard event bus (always created, used for state tracking even without UI)
	dashBus := dashboard.NewEventBus(256)
	dashState := dashboard.NewStateTracker(dashBus, strings.TrimSpace(version))

	// Set up context with signal handling for graceful shutdown
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGINT, syscall.SIGTERM)

	// Create vrun manager to prepare workspace and start Varnish
	logger := slog.Default()
	varnishMgr := vrun.New(cfg.WorkDir, logger.With("component", "vrun"), cfg.VarnishDir)

	// Prepare workspace (creates secret file)
	if err := varnishMgr.PrepareWorkspace(); err != nil {
		return fmt.Errorf("varnishMgr.PrepareWorkspace: %w", err)
	}

	// Get the generated secret for varnishadm
	secret := varnishMgr.GetSecret()

	// Create components
	// 1. varnishadm server - listens for connections from Varnish
	vadm := varnishadm.New(uint16(cfg.AdminPort), secret, logger.With("component", "varnishadm"))

	// Start graceful shutdown goroutine (needs vadm + varnishDir)
	go func() {
		sig := <-sigCh
		slog.Info("received signal, initiating graceful shutdown", "signal", sig)

		// Set draining state - health endpoint will return 503
		dashState.SetDraining()

		// Wait for k8s to propagate endpoint removal so no new connections arrive.
		time.Sleep(2 * time.Second)

		// Lower timeout_idle so keep-alive sessions close quickly after their
		// last request completes, allowing sess_closed to converge.
		if _, err := vadm.ParamSet("timeout_idle", "1"); err != nil {
			slog.Warn("failed to set timeout_idle", "error", err)
		}

		// Use a dedicated context with timeout for draining, independent of the
		// main ctx. Leave headroom before k8s terminationGracePeriodSeconds (30s).
		drainCtx, drainCancel := context.WithTimeout(context.Background(), 25*time.Second)
		defer drainCancel()

		// Poll active sessions every second until drained or deadline
		ticker := time.NewTicker(1 * time.Second)
		defer ticker.Stop()
		var lastActive int64 = -1
		// Tolerate transient varnishstat failures: keep polling rather than
		// aborting the drain early (which would cut off in-flight connections).
		// The drainCtx deadline still bounds the loop; the counter just caps
		// how many consecutive failures we ride out before giving up.
		consecutiveErrors := 0
		const maxConsecutiveErrors = 5
		for {
			select {
			case <-drainCtx.Done():
				slog.Warn("drain deadline exceeded, forcing shutdown")
				goto shutdown
			case <-ticker.C:
			}
			active, err := varnishstat.ActiveSessions(drainCtx, cfg.VarnishDir)
			if err != nil {
				consecutiveErrors++
				slog.Warn("failed to fetch session count during drain",
					"error", err, "consecutive_errors", consecutiveErrors)
				if consecutiveErrors >= maxConsecutiveErrors {
					slog.Warn("too many consecutive session-count failures, proceeding with shutdown")
					break
				}
				continue
			}
			consecutiveErrors = 0
			if active != lastActive {
				slog.Info("draining connections", "active_sessions", active)
				lastActive = active
			}
			if active == 0 {
				break
			}
		}

	shutdown:
		// Stop varnish child process cleanly
		slog.Info("connections drained, stopping varnish child process")
		if _, err := vadm.Stop(); err != nil {
			slog.Warn("varnishadm stop failed", "error", err)
		}

		slog.Info("drain complete, shutting down")
		cancel()
	}()

	// 2. ghost watcher - watches routing config and EndpointSlices
	ghostWatcher := ghost.NewWatcher(
		k8sClient,
		cfg.GhostConfigPath,
		cfg.VarnishHTTPAddr,
		cfg.Namespace,
		cfg.ConfigMapName,
		logger.With("component", "ghost"),
	)
	ghostWatcher.SetDashboard(dashBus, dashState)

	// 3. VCL reloader - converges varnishd's master, slot labels and route
	// VCLs on the gateway's ConfigMaps via varnishadm
	vclReloader := vcl.New(
		vadm,
		vcl.DefaultKeepCount,
		k8sClient,
		cfg.ConfigMapName,
		cfg.Namespace,
		logger.With("component", "vcl"),
	)
	vclReloader.SetDashboard(dashBus)
	vclReloader.SetRouteVCLConfigMap(cfg.RouteVCLConfigMapName)
	vclReloader.SetStatusWriter(dynClient, cfg.PodName)
	vclReloader.SetCompileThrottle(cfg.RouteVCLCompileRate, cfg.RouteVCLCompileBurst)

	// 4. TLS reloader - watches TLS cert directory and hot-reloads certs (if TLS enabled)
	var tlsReloader *vtls.Reloader
	if cfg.TLSCertDir != "" {
		tlsReloader = vtls.New(vadm, cfg.TLSCertDir, logger.With("component", "tls"))
		tlsReloader.SetDashboard(dashBus)
	}

	// 5. Cache invalidation watcher (if gateway name is configured)
	var invWatcher *invalidation.Watcher
	if cfg.GatewayName != "" && cfg.PodName != "" {
		invWatcher = invalidation.NewWatcher(
			dynClient,
			k8sClient,
			cfg.VarnishHTTPAddr,
			cfg.GatewayName,
			cfg.Namespace,
			cfg.PodName,
			logger.With("component", "invalidation"),
		)
	}

	// Build varnishd arguments
	listenAddrs := cfg.VarnishListen
	if len(cfg.TLSListen) > 0 {
		listenAddrs = append(listenAddrs, cfg.TLSListen...)
	}
	varnishCfg := &vrun.Config{
		WorkDir:    cfg.WorkDir,
		AdminPort:  cfg.AdminPort,
		VarnishDir: cfg.VarnishDir,
		Listen:     listenAddrs,
		Storage:    cfg.VarnishStorage,
		ExtraArgs:  cfg.VarnishdExtraArgs,
	}
	varnishArgs, err := vrun.BuildArgs(varnishCfg)
	if err != nil {
		return fmt.Errorf("vrun.BuildArgs: %w", err)
	}

	// Start Varnish (manager process only, no VCL loaded yet)
	// We need readyCh before starting ghost watcher so it can wait for Varnish
	slog.Debug("starting Varnish", "args", varnishArgs)
	g, gctx, readyCh, err := startVarnish(ctx, varnishMgr, varnishArgs)
	if err != nil {
		return err
	}

	// Set up Prometheus metrics
	promReg := prometheus.NewRegistry()
	promReg.MustRegister(collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	promReg.MustRegister(collectors.NewGoCollector())
	promReg.MustRegister(varnishstat.NewCollector(cfg.VarnishDir, logger.With("component", "varnishstat")))
	k8sutil.RegisterClientGoMetrics(promReg)
	chapMetrics := newChaperoneMetrics(promReg)

	// Health server: bound to the pod interface because the kubelet reaches
	// the readiness probe (/health) and the preStop hook (/drain) via the pod
	// IP, and Prometheus scrapes /metrics. /drain is token-gated so a peer pod
	// cannot drain the gateway with a single unauthenticated request.
	mux := http.NewServeMux()
	mux.HandleFunc("/health", makeHealthHandler(dashState))
	mux.HandleFunc("/drain", makeDrainHandler(dashState, cfg.DrainToken))
	mux.Handle("/metrics", promhttp.HandlerFor(promReg, promhttp.HandlerOpts{}))

	healthServer := &http.Server{
		Addr:    cfg.HealthAddr,
		Handler: mux,
		// Health/metrics/drain requests are all small and fast, so cap every
		// phase to defend against Slowloris-style slow-header/body attacks.
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	// Debug server: pprof + backend.list, bound to loopback only. These carry
	// no auth and are diagnostic, so they must not be exposed on the pod
	// interface. Reach them with `kubectl port-forward`, which forwards into
	// the pod netns and can connect to 127.0.0.1.
	debugMux := http.NewServeMux()
	debugMux.HandleFunc("/debug/backends", makeBackendsHandler(vadm))
	debugMux.HandleFunc("/debug/pprof/", pprof.Index)
	debugMux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	debugMux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	debugMux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	debugMux.HandleFunc("/debug/pprof/trace", pprof.Trace)

	debugServer := &http.Server{
		Addr:    cfg.DebugAddr,
		Handler: debugMux,
		// pprof profile/trace stream for their full duration (default 30s and
		// up), so leave WriteTimeout unbounded. ReadHeaderTimeout + IdleTimeout
		// still bound header stalls and idle keep-alives.
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	// Start the remaining components in the errgroup varnishd runs in.

	// Start varnishadm server
	g.Go(func() error {
		if err := vadm.Run(gctx); err != nil && !errors.Is(err, context.Canceled) {
			return fmt.Errorf("varnishadm.Run: %w", err)
		}
		return nil
	})

	// Start ghost watcher (with readyCh so it waits for Varnish before initial reload)
	g.Go(func() error {
		if err := ghostWatcher.Run(gctx, readyCh); err != nil && !errors.Is(err, context.Canceled) {
			return fmt.Errorf("ghostWatcher.Run: %w", err)
		}
		return nil
	})

	// Start VCL reloader
	g.Go(func() error {
		if err := vclReloader.Run(gctx); err != nil && !errors.Is(err, context.Canceled) {
			return fmt.Errorf("vclReloader.Run: %w", err)
		}
		return nil
	})

	// Start TLS reloader (if TLS enabled)
	if tlsReloader != nil {
		g.Go(func() error {
			if err := tlsReloader.Run(gctx); err != nil && !errors.Is(err, context.Canceled) {
				return fmt.Errorf("tlsReloader.Run: %w", err)
			}
			return nil
		})

		// Listen for fatal TLS reload errors
		g.Go(func() error {
			select {
			case err := <-tlsReloader.FatalError():
				slog.Error("fatal TLS reload error - exiting", "error", err)
				return err
			case <-gctx.Done():
				return nil
			}
		})
	}

	// Start invalidation watcher (if configured)
	if invWatcher != nil {
		g.Go(func() error {
			if err := invWatcher.Run(gctx, readyCh); err != nil && !errors.Is(err, context.Canceled) {
				return fmt.Errorf("invWatcher.Run: %w", err)
			}
			return nil
		})
	}

	// Health server
	g.Go(func() error {
		slog.Debug("health server starting", "addr", cfg.HealthAddr)
		if err := healthServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("healthServer.ListenAndServe: %w", err)
		}
		return nil
	})

	// Shutdown health server when context is cancelled
	g.Go(func() error {
		<-gctx.Done()
		if err := healthServer.Close(); err != nil {
			slog.Error("health server close failed", "error", err)
		}
		return nil
	})

	// Debug server (loopback-only: pprof + backend.list)
	g.Go(func() error {
		slog.Debug("debug server starting", "addr", cfg.DebugAddr)
		if err := debugServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("debugServer.ListenAndServe: %w", err)
		}
		return nil
	})

	// Shutdown debug server when context is cancelled
	g.Go(func() error {
		<-gctx.Done()
		if err := debugServer.Close(); err != nil {
			slog.Error("debug server close failed", "error", err)
		}
		return nil
	})

	// Startup sequence: wait for varnishadm connection, load VCL, start child
	g.Go(func() error {
		// Step 1: Wait for varnishadm connection
		slog.Debug("waiting for varnishadm connection")
		select {
		case <-vadm.Connected():
			slog.Debug("varnishadm connected")
			dashboard.PublishVarnishConnected(dashBus)
		case <-gctx.Done():
			return nil
		}

		// Step 2: Wait for initial VCL load.
		// The VCL reloader's ConfigMap informer drives the first load via
		// its AddFunc; we just wait for that to complete. Calling Reload()
		// here would race with the informer and load the same VCL twice,
		// which trips a ghost vcl_fini director-cleanup assertion the
		// moment the child starts pushing VCLs.
		slog.Debug("waiting for initial VCL load")
		select {
		case <-vclReloader.Ready():
			slog.Info("initial VCL loaded")
		case <-gctx.Done():
			return nil
		}

		// Step 2.5: Wait for the first route VCL slot pass, so a restarted
		// pod does not answer programmed slots with the placeholder's 503
		// while their route VCLs are still compiling.
		slotsStart := time.Now()
		slotsTick := time.NewTicker(10 * time.Second)
	waitSlots:
		for {
			select {
			case <-vclReloader.SlotsReady():
				slog.Info("route VCL slots loaded", "waited", time.Since(slotsStart).Round(time.Millisecond))
				break waitSlots
			case <-slotsTick.C:
				slog.Info("waiting for route VCL slot pass", "elapsed", time.Since(slotsStart).Round(time.Second))
			case <-gctx.Done():
				slotsTick.Stop()
				return nil
			}
		}
		slotsTick.Stop()

		// Step 3: Start the child process
		slog.Debug("starting Varnish child process")
		if _, err := vadm.Start(); err != nil {
			return fmt.Errorf("vadm.Start: %w", err)
		}

		// Step 4: Wait for child to signal readiness
		select {
		case <-readyCh:
			// Varnish child is running
		case <-gctx.Done():
			return nil
		}

		// Step 4.5: Load TLS certificates (if TLS enabled)
		// Must happen after child starts — tls.cert.load is a child-level command
		if tlsReloader != nil {
			slog.Debug("loading TLS certificates", "dir", cfg.TLSCertDir)
			if err := tlsReloader.LoadAll(); err != nil {
				return fmt.Errorf("initial TLS cert load: %w", err)
			}
			slog.Info("TLS certificates loaded")
		}

		// Step 5: Wait for ghost watcher to complete first backend reload
		select {
		case <-ghostWatcher.Ready():
			dashState.SetReady()
		case <-gctx.Done():
		}
		return nil
	})

	// Metrics updater: subscribes to dashboard events and increments Prometheus counters
	g.Go(func() error {
		return runMetricsUpdater(gctx, dashBus, chapMetrics)
	})

	// State tracker: applies route VCL snapshots from the event bus
	g.Go(func() error {
		return dashState.Run(gctx)
	})

	// Start dashboard server (if configured)
	if cfg.DashboardAddr != "" {
		dashServer := dashboard.NewServer(
			cfg.DashboardAddr, dashState, dashBus,
			logger.With("component", "dashboard"),
			cfg.VarnishDir,
		)
		g.Go(func() error {
			if err := dashServer.Run(gctx); err != nil {
				return fmt.Errorf("dashServer.Run: %w", err)
			}
			return nil
		})
	}

	slog.Info("all components started, waiting for shutdown")
	if err := g.Wait(); err != nil {
		return err
	}
	slog.Info("shutting down")
	return nil
}

// startVarnish starts varnishd and returns the errgroup that all other
// components must run in, with its context.
//
// If any goroutine in the group returns a non-nil error, the context is
// cancelled, signalling all other goroutines to shut down. varnishd has to be
// started with that context too: the group waits for it to exit, so with the
// parent context a failed component would leave chaperone hanging, with varnishd
// running and nothing managing it.
func startVarnish(ctx context.Context, mgr *vrun.Manager, args []string) (*errgroup.Group, context.Context, <-chan struct{}, error) {
	g, gctx := errgroup.WithContext(ctx)
	readyCh, err := mgr.Start(gctx, "", args)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("varnishMgr.Start: %w", err)
	}
	g.Go(func() error {
		if err := mgr.Wait(); err != nil && !errors.Is(err, context.Canceled) {
			return fmt.Errorf("varnishMgr.Wait: %w", err)
		}
		return nil
	})
	return g, gctx, readyCh, nil
}

func makeHealthHandler(state *dashboard.StateTracker) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !state.IsReady() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("not ready"))
			return
		}
		if state.IsDraining() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("draining"))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}
}

// makeDrainHandler returns the /drain handler. Draining flips readiness to 503,
// so it must be authenticated: without a token, any pod that can reach the pod
// interface could take the gateway out of rotation with a single request.
//
// The endpoint lives on the pod interface (not loopback) because the kubelet
// invokes it from the preStop lifecycle hook against the pod IP. The shared
// token — supplied by the operator via both the DRAIN_TOKEN env var and the
// preStop hook's X-Drain-Token header — is the access control. The kubelet
// HTTPGet lifecycle handler can only issue GET, so we cannot additionally
// require POST here; the token alone closes the cross-pod DoS.
func makeDrainHandler(state *dashboard.StateTracker, token string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if token == "" {
			// No token configured: refuse rather than drain on any request.
			slog.Warn("drain requested but DRAIN_TOKEN is unset; refusing")
			http.Error(w, "drain endpoint disabled", http.StatusForbidden)
			return
		}
		provided := r.Header.Get("X-Drain-Token")
		if subtle.ConstantTimeCompare([]byte(provided), []byte(token)) != 1 {
			slog.Warn("drain requested with missing or invalid token; rejecting", "remote", r.RemoteAddr)
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		state.SetDraining()
		slog.Info("drain requested via endpoint, health will now return 503")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("draining"))
	}
}

// makeBackendsHandler creates a handler that exposes varnishadm backend.list output
// Supports query parameters:
//   - format=json: Return JSON output (backend.list -j)
//   - detailed=true: Return detailed output (backend.list -p)
func makeBackendsHandler(vadm *varnishadm.Server) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		// Parse query parameters
		format := r.URL.Query().Get("format")
		detailed := r.URL.Query().Get("detailed") == "true"

		// Determine flags
		var jsonMode bool
		if format == "json" {
			jsonMode = true
			detailed = false // JSON mode takes precedence
		}

		// Execute backend.list command
		resp, err := vadm.BackendList(detailed, jsonMode)
		if err != nil {
			slog.Error("backend.list failed", "error", err)
			http.Error(w, fmt.Sprintf("backend.list error: %v", err), http.StatusInternalServerError)
			return
		}

		// Check response status
		if resp.StatusCode() != 200 {
			slog.Warn("backend.list returned non-OK status", "status", resp.StatusCode())
			http.Error(w, fmt.Sprintf("backend.list status %d: %s", resp.StatusCode(), resp.Payload()), http.StatusInternalServerError)
			return
		}

		// Set content type based on format
		if jsonMode {
			w.Header().Set("Content-Type", "application/json")
		} else {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		}

		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(resp.Payload()))
	}
}
