package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/KimMachineGun/automemlimit/memlimit"
	"github.com/google/uuid"
	"github.com/jpillora/backoff"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/rs/zerolog"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/grpclog"

	"github.com/grafana/synthetic-monitoring-agent/internal/adhoc"
	"github.com/grafana/synthetic-monitoring-agent/internal/cache"
	"github.com/grafana/synthetic-monitoring-agent/internal/cals"
	"github.com/grafana/synthetic-monitoring-agent/internal/checks"
	"github.com/grafana/synthetic-monitoring-agent/internal/cluster"
	"github.com/grafana/synthetic-monitoring-agent/internal/feature"
	"github.com/grafana/synthetic-monitoring-agent/internal/http"
	"github.com/grafana/synthetic-monitoring-agent/internal/k6runner"
	"github.com/grafana/synthetic-monitoring-agent/internal/k6version"
	"github.com/grafana/synthetic-monitoring-agent/internal/labelmode"
	"github.com/grafana/synthetic-monitoring-agent/internal/limits"
	"github.com/grafana/synthetic-monitoring-agent/internal/metamonitoring"
	"github.com/grafana/synthetic-monitoring-agent/internal/pusher"
	pusherV1 "github.com/grafana/synthetic-monitoring-agent/internal/pusher/v1"
	pusherV2 "github.com/grafana/synthetic-monitoring-agent/internal/pusher/v2"
	"github.com/grafana/synthetic-monitoring-agent/internal/scraper"
	"github.com/grafana/synthetic-monitoring-agent/internal/secrets"
	"github.com/grafana/synthetic-monitoring-agent/internal/telemetry"
	"github.com/grafana/synthetic-monitoring-agent/internal/tenants"
	"github.com/grafana/synthetic-monitoring-agent/internal/usage"
	"github.com/grafana/synthetic-monitoring-agent/internal/version"
	"github.com/grafana/synthetic-monitoring-agent/pkg/pb/synthetic_monitoring"
)

const (
	exitFail             = 1
	defTelemetryTimeSpan = 5 // min
)

// run is the main entry point for the program.
//
// TODO(mem): refactor this function to be more readable.
//
//nolint:gocyclo // this function is doing a lot of configuration, and it ends up being long and with lots of branches.
func run(args []string, stdout io.Writer) error {
	flags := flag.NewFlagSet(filepath.Base(args[0]), flag.ExitOnError)

	var (
		features = feature.NewCollection()
		config   = struct {
			DevMode                   bool
			Debug                     bool
			Verbose                   bool
			ReportVersion             bool
			GrpcApiServerAddr         string
			GrpcInsecure              bool
			ApiToken                  Secret
			EnableChangeLogLevel      bool
			EnableDisconnect          bool
			EnablePProf               bool
			PprofBlockProfileRate     int
			PprofMutexProfileFraction int
			HttpListenAddr            string
			K6URI                     string
			K6Repository              string
			K6BlacklistedIP           string
			BrowserPool               browserPoolConfig
			SelectedPublisher         string
			TelemetryTimeSpan         int
			AutoMemLimit              bool
			MemLimitRatio             float64
			DisableK6                 bool
			DisableUsageReports       bool
			CacheType                 cache.Kind
			CacheLocalCapacity        int
			CacheLocalTTL             time.Duration
			MemcachedServers          StringList
			MemcachedTLS              memcachedTLSFlags
			PushTelemetry             bool
			MetricsInterval           time.Duration

			Cluster clusterConfig
		}{
			GrpcApiServerAddr:         "localhost:4031",
			HttpListenAddr:            "localhost:4050",
			K6URI:                     "",
			K6Repository:              "/usr/libexec/sm-k6",
			K6BlacklistedIP:           "10.0.0.0/8",
			SelectedPublisher:         pusherV2.Name,
			TelemetryTimeSpan:         defTelemetryTimeSpan,
			AutoMemLimit:              true,
			MemLimitRatio:             0.9,
			CacheType:                 cache.KindAuto,
			CacheLocalCapacity:        10000,
			CacheLocalTTL:             5 * time.Minute,
			MetricsInterval:           time.Minute,
			PprofBlockProfileRate:     1_000_000,
			PprofMutexProfileFraction: 100,
			Cluster: clusterConfig{
				ListenPort:             cluster.DefaultListenPort,
				MinimumSizeWaitTimeout: cluster.DefaultMinimumSizeWaitTimeout,
				RejoinInterval:         cluster.DefaultRejoinInterval,
			},
		}
	)

	flags.BoolVar(&config.DevMode, "dev", config.DevMode, "turn on all development flags")
	flags.BoolVar(&config.Debug, "debug", config.Debug, "debug output (enables verbose)")
	flags.BoolVar(&config.Verbose, "verbose", config.Verbose, "verbose logging")
	flags.BoolVar(&config.ReportVersion, "version", config.ReportVersion, "report version and exit")
	flags.StringVar(&config.GrpcApiServerAddr, "api-server-address", config.GrpcApiServerAddr, "GRPC API server address")
	flags.BoolVar(&config.GrpcInsecure, "api-insecure", config.GrpcInsecure, "Don't use TLS with connections to GRPC API")
	flags.Var(&config.ApiToken, "api-token", `synthetic monitoring probe authentication token (default "")`)
	flags.BoolVar(&config.EnableChangeLogLevel, "enable-change-log-level", config.EnableChangeLogLevel, "enable changing the log level at runtime")
	flags.BoolVar(&config.EnableDisconnect, "enable-disconnect", config.EnableDisconnect, "enable HTTP /disconnect endpoint")
	flags.BoolVar(&config.EnablePProf, "enable-pprof", config.EnablePProf, "exposes profiling data via HTTP /debug/pprof/ endpoint")
	flags.IntVar(&config.PprofBlockProfileRate, "block-profile-rate", config.PprofBlockProfileRate, "block profile sampling rate in nanoseconds (only when profiling is enabled)")
	flags.IntVar(&config.PprofMutexProfileFraction, "mutex-profile-fraction", config.PprofMutexProfileFraction, "fraction of mutex contention events reported, 1/N (only when profiling is enabled)")
	flags.StringVar(&config.HttpListenAddr, "listen-address", config.HttpListenAddr, "listen address")
	flags.StringVar(&config.K6URI, "k6-uri", config.K6URI, "Path or URI to a specific k6 binary, overrides k6 version autodetection")
	flags.StringVar(&config.K6Repository, "k6-repository", config.K6Repository, "path to folder containing k6 binaries")
	flags.StringVar(&config.K6BlacklistedIP, "blocked-nets", config.K6BlacklistedIP,
		"Comma-separated list of IP networks to block in CIDR notation, without spaces. Setting this to an empty string, or '0.0.0.0/32', will disable the blocklist.")
	flags.StringVar(&config.SelectedPublisher, "publisher", config.SelectedPublisher, "publisher type")
	flags.IntVar(&config.TelemetryTimeSpan, "telemetry-time-span", config.TelemetryTimeSpan, "time span between telemetry push executions per tenant")
	flags.BoolVar(&config.AutoMemLimit, "enable-auto-memlimit", config.AutoMemLimit, "automatically set GOMEMLIMIT")
	flags.BoolVar(&config.DisableK6, "disable-k6", config.DisableK6, "disables running k6 checks on this probe")
	flags.BoolVar(&config.DisableUsageReports, "disable-usage-reports", config.DisableUsageReports, "Disable anonymous usage reports")
	flags.Float64Var(&config.MemLimitRatio, "memlimit-ratio", config.MemLimitRatio, "fraction of available memory to use")
	flags.Var(&features, "features", "optional feature flags")
	flags.Var(&config.CacheType, "cache-type", "cache type: auto (memcached if servers provided, else local), memcached, local, or noop")
	flags.IntVar(&config.CacheLocalCapacity, "cache-local-capacity", config.CacheLocalCapacity, "maximum number of items in local cache")
	flags.DurationVar(&config.CacheLocalTTL, "cache-local-ttl", config.CacheLocalTTL, "default TTL for local cache items")
	flags.Var(&config.MemcachedServers, "memcached-servers", "memcached servers")
	flags.BoolVar(&config.MemcachedTLS.Enabled, "memcached-tls", config.MemcachedTLS.Enabled, "use TLS for connections to memcached servers")
	flags.StringVar(&config.MemcachedTLS.CAFile, "memcached-tls-ca-file", config.MemcachedTLS.CAFile, "PEM file with CA certificates used to verify memcached servers (default: system roots)")
	flags.StringVar(&config.MemcachedTLS.CertFile, "memcached-tls-cert-file", config.MemcachedTLS.CertFile, "PEM client certificate presented to memcached servers; re-read for every new connection")
	flags.StringVar(&config.MemcachedTLS.KeyFile, "memcached-tls-key-file", config.MemcachedTLS.KeyFile, "PEM private key for -memcached-tls-cert-file; re-read for every new connection")
	flags.StringVar(&config.MemcachedTLS.ServerName, "memcached-tls-server-name", config.MemcachedTLS.ServerName, "server name verified in every memcached server's certificate; required when -memcached-servers hosts differ (default: their common host)")
	flags.DurationVar(&config.MetricsInterval, "metrics-push-interval", config.MetricsInterval, "interval between internal metrics push cycles")
	flags.BoolVar(&config.PushTelemetry, "experimental-push-telemetry", config.PushTelemetry, "enable pushing telemetry to the probe's tenant databases")
	flags.BoolVar(&config.BrowserPool.Enabled, "browser-pool-enabled", config.BrowserPool.Enabled, "[experimental] use remote browser sessions from an external browser (crocochrome) pool for browser checks instead of a local Chromium; requires -browser-pool-addresses")
	flags.Var(&config.BrowserPool.Addresses, "browser-pool-addresses", "[experimental] comma-separated external browser (crocochrome) pool instances as host[:port]; prefixes: dns+ (A/AAAA), dnssrv+ (SRV then A/AAAA), dnssrvnoa+ (SRV only); without a prefix A/AAAA then SRV; instances are addressed as http://host:port, port defaults to 8080; requires -browser-pool-enabled")

	flags.BoolVar(&config.Cluster.Enabled, "cluster-enabled", config.Cluster.Enabled, "[experimental] form a gossip cluster so checks are split across agents (each check runs on one owning agent)")
	flags.StringVar(&config.Cluster.NodeName, "cluster-node-name", config.Cluster.NodeName, "[experimental] unique, stable name for this node in the cluster (default: hostname)")
	flags.StringVar(&config.Cluster.AdvertiseAddress, "cluster-advertise-address", config.Cluster.AdvertiseAddress, "[experimental] address other nodes use to reach this one, host[:port]; the port defaults to cluster-listen-port (default: resolved from cluster-advertise-interfaces)")
	flags.Var(&config.Cluster.AdvertiseInterfaces, "cluster-advertise-interfaces", "[experimental] interfaces to pick the advertise address from when cluster-advertise-address is unset (default: eth0,en0)")
	flags.IntVar(&config.Cluster.ListenPort, "cluster-listen-port", config.Cluster.ListenPort, "[experimental] port for gossip traffic (plaintext HTTP/2)")
	flags.StringVar(&config.Cluster.Label, "cluster-name", config.Cluster.Label, "[experimental] name to prevent nodes without this identifier from joining the cluster")
	flags.Var(&config.Cluster.JoinAddresses, "cluster-join-addresses", "[experimental] comma-separated peers to join as host[:port]; prefixes: dns+ (A/AAAA), dnssrv+ (SRV then A/AAAA), dnssrvnoa+ (SRV only); without a prefix A/AAAA then SRV; the port defaults to cluster-listen-port")
	flags.IntVar(&config.Cluster.MinimumSize, "cluster-wait-for-size", config.Cluster.MinimumSize, "[experimental] wait for the cluster to reach this many nodes (incl. self) before running checks; 0 or 1 disables waiting")
	flags.DurationVar(&config.Cluster.MinimumSizeWaitTimeout, "cluster-wait-timeout", config.Cluster.MinimumSizeWaitTimeout, "[experimental] maximum time to wait for cluster-wait-for-size before running checks anyway (fail-open); 0 waits forever")
	flags.DurationVar(&config.Cluster.RejoinInterval, "cluster-rejoin-interval", config.Cluster.RejoinInterval, "[experimental] how often to re-resolve peers and re-join, healing split-brain (e.g. nodes that bootstrapped alone); 0 disables rejoining")

	if err := flags.Parse(args[1:]); err != nil {
		return err
	}

	if config.ReportVersion {
		fmt.Printf(
			"%s version=\"%s\" buildstamp=\"%s\" commit=\"%s\"\n",
			flags.Name(),
			version.Short(),
			version.Buildstamp(),
			version.Commit(),
		)

		return nil
	}

	if config.DevMode {
		config.Debug = true
		config.EnableChangeLogLevel = true
		config.EnableDisconnect = true
		config.EnablePProf = true
	}

	if config.AutoMemLimit {
		err := setupGoMemLimit(config.MemLimitRatio)
		if err != nil {
			return err
		}
	}

	if !config.DisableK6 {
		if err := features.Set(feature.K6); err != nil {
			return fmt.Errorf("cannot set k6 feature: %w", err)
		}
	}

	if _, _, err := net.SplitHostPort(config.GrpcApiServerAddr); err != nil {
		// SplitHostPort errors if the address has no port. This is intended, as omitting the port in the address is
		// almost likely a user error that is hard to troubleshoot otherwise.
		return fmt.Errorf("parsing GRPC api server address %q: %w", config.GrpcApiServerAddr, err)
	}

	if err := validateBrowserPoolConfig(config.BrowserPool); err != nil {
		return err
	}

	memcachedTLS, err := config.MemcachedTLS.config()
	if err != nil {
		return err
	}

	// If the token is provided on the command line, prefer that. Otherwise
	// pull it from the environment variable SM_AGENT_API_TOKEN. If that's
	// not available, fallback to API_TOKEN, which was the environment
	// variable name previously used in the systemd unit files.
	//
	// Using API_TOKEN should be deprecated after March 1st, 2023.
	config.ApiToken = apiToken(config.ApiToken)

	if config.ApiToken == "" {
		return fmt.Errorf("invalid API token")
	}

	baseCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	g, ctx := errgroup.WithContext(baseCtx)

	zerolog.TimeFieldFormat = zerolog.TimeFormatUnixMs

	zl := zerolog.New(stdout).With().Timestamp().Str("program", filepath.Base(args[0])).Logger()

	switch {
	case config.Debug:
		zerolog.SetGlobalLevel(zerolog.DebugLevel)

		zlGrpc := zl.With().Str("component", "grpc-go").Logger()
		zl = zl.With().Caller().Logger()
		config.Verbose = true

		grpclog.SetLoggerV2(grpclog.NewLoggerV2WithVerbosity(zlGrpc, zlGrpc, zlGrpc, 99))

	case config.Verbose:
		zerolog.SetGlobalLevel(zerolog.InfoLevel)

	default:
		zerolog.SetGlobalLevel(zerolog.WarnLevel)
	}

	g.Go(func() error {
		return signalHandler(ctx, zl.With().Str("subsystem", "signal handler").Logger())
	})

	zl.Info().
		Str("version", version.Short()).
		Str("commit", version.Commit()).
		Str("buildstamp", version.Buildstamp()).
		Str("features", features.String()).
		Interface("config", config).
		Msg("starting")

	notifyAboutDeprecatedFeatureFlags(features, zl)

	var usageReporter usage.Reporter

	switch {
	case config.DisableUsageReports:
		usageReporter = usage.NewNoOPReporter()
	default:
		usageReporter = usage.NewHTTPReporter(usage.ProdStatsEndpoint)

		zl.Info().Msg("enabled collecting anonymous usage reports. You can disable collection by setting -disable-usage-reports.")
	}

	promRegisterer := prometheus.NewRegistry()

	if err := registerMetrics(promRegisterer); err != nil {
		return err
	}

	cacheClient, err := setupCache(
		ctx,
		config.CacheType,
		config.MemcachedServers,
		memcachedTLS,
		config.CacheLocalCapacity,
		config.CacheLocalTTL,
		&zl,
	)
	if err != nil {
		return err
	}

	// to know if probe is connected to API
	readynessHandler := NewReadynessHandler()

	router := NewMux(MuxOpts{
		Logger:                zl.With().Str("subsystem", "mux").Logger(),
		PromRegisterer:        promRegisterer,
		isReady:               readynessHandler,
		changeLogLevelEnabled: config.EnableChangeLogLevel,
		disconnectEnabled:     config.EnableDisconnect,
		pprof: pprofOpts{
			enabled:              config.EnablePProf,
			blockProfileRate:     config.PprofBlockProfileRate,
			mutexProfileFraction: config.PprofMutexProfileFraction,
		},
	})

	httpConfig := http.Config{
		ListenAddr:   config.HttpListenAddr,
		Logger:       zl.With().Str("subsystem", "http").Logger(),
		ReadTimeout:  5 * time.Second,
		WriteTimeout: 60 * time.Second,
		IdleTimeout:  15 * time.Second,
	}

	httpServer := http.NewServer(ctx, router, httpConfig)

	httpListener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", httpServer.ListenAddr())
	if err != nil {
		return err
	}

	g.Go(func() error {
		<-ctx.Done()

		timeoutCtx, timeoutCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer timeoutCancel()

		// we probably cannot do anything meaningful with this
		// error but return it anyways.
		return httpServer.Shutdown(timeoutCtx)
	})

	g.Go(func() error {
		return httpServer.Run(httpListener)
	})

	tenantCh := make(chan synthetic_monitoring.Tenant)

	// Identifies this process to the API and in telemetry.
	instance := uuid.New().String()

	conn, err := newAPIServerClient(config.GrpcApiServerAddr, config.GrpcInsecure, string(config.ApiToken), instance)
	if err != nil {
		return fmt.Errorf("dialing GRPC server %s: %w", config.GrpcApiServerAddr, err)
	}
	defer conn.Close()

	var k6Runner k6runner.Runner

	if features.IsSet(feature.K6) {
		if err := validateCIDRs(config.K6BlacklistedIP); err != nil {
			return err
		}

		browserPool, err := buildBrowserPool(ctx, config.BrowserPool,
			zl.With().Str("subsystem", "browser_pool").Logger(), promRegisterer)
		if err != nil {
			return fmt.Errorf("building browser pool: %w", err)
		}

		k6Runner, err = k6runner.New(k6runner.RunnerOpts{
			Uri:           config.K6URI,
			Repository:    config.K6Repository,
			BlacklistedIP: config.K6BlacklistedIP,
			Registerer:    promRegisterer,
			BrowserPool:   browserPool,
		})
		if err != nil {
			return fmt.Errorf("building k6 runner: %w", err)
		}
	} else if config.BrowserPool.Enabled {
		zl.Warn().Msg("browser pool configured but the k6 feature is disabled; ignoring")
	}

	tm := tenants.NewManager(
		ctx,
		synthetic_monitoring.NewTenantsClient(conn),
		tenantCh,
		tenants.DefaultCacheTimeout,
		cacheClient,
		zl.With().Str("subsystem", "tenant_manager").Logger(),
	)

	pusherRegistry := pusher.NewRegistry[pusher.Factory]()
	pusherRegistry.MustRegister(pusherV1.Name, pusherV1.NewPublisher)
	pusherRegistry.MustRegister(pusherV2.Name, pusherV2.NewPublisher)

	publisherFactory, err := pusherRegistry.Lookup(config.SelectedPublisher)
	if err != nil {
		return fmt.Errorf("creating publisher: %w", err)
	}

	publisher := publisherFactory(ctx, tm, zl.With().Str("subsystem", "publisher").Str("version", config.SelectedPublisher).Logger(), promRegisterer)
	limits := limits.NewTenantLimits(tm)
	secretProvider := secrets.NewSecretProvider(tm, 60*time.Second, zl.With().Str("subsystem", "secretstore").Logger())
	cals := cals.NewCostAttributionLabels(tm)

	telemetry := telemetry.NewTelemeter(
		ctx, instance, time.Duration(config.TelemetryTimeSpan)*time.Minute,
		synthetic_monitoring.NewTelemetryClient(conn),
		zl.With().Str("subsystem", "telemetry").Logger(),
		promRegisterer,
	)

	probeCh := make(chan *synthetic_monitoring.Probe, 1)

	// Build the cluster node.
	// When clustering is disabled, the updater uses the mono node (owns everything),
	// The updater needs the node, so it is built first; the node is started after the updater exists.
	var (
		clusterNode     = cluster.NewMono() // passed to the updater
		ringNode        *cluster.RingNode   // set + started only when clustering is enabled
		clusterNodeName string
	)

	if config.Cluster.Enabled {
		zl.Warn().Msg("clustering is experimental: the -cluster-* flags and their behavior may change or be removed in future releases")

		var hostnameErr error

		clusterNodeName, hostnameErr = resolveClusterNodeName(config.Cluster.NodeName, os.Hostname)
		if hostnameErr != nil {
			zl.Warn().
				Err(hostnameErr).
				Str("nodeName", clusterNodeName).
				Msg("failed to resolve hostname; using generated cluster node name")
		}

		ringNode, err = buildClusterNode(config.Cluster, clusterNodeName, zl.With().Str("subsystem", "cluster").Logger(), promRegisterer)
		if err != nil {
			return err
		}

		clusterNode = ringNode
	}

	checksUpdater, err := checks.NewUpdater(checks.UpdaterOptions{
		Conn:                  conn,
		Logger:                zl.With().Str("subsystem", "updater").Logger(),
		Backoff:               newConnectionBackoff(),
		Publisher:             publisher,
		TenantCh:              tenantCh,
		ProbeCh:               probeCh,
		IsConnected:           readynessHandler.Set,
		PromRegisterer:        promRegisterer,
		Features:              features,
		K6Runner:              k6Runner,
		ScraperFactory:        scraper.New,
		TenantLimits:          limits,
		SecretProvider:        secretProvider,
		Telemeter:             telemetry,
		UsageReporter:         usageReporter,
		CostAttributionLabels: cals,
		LabellingMode:         labelmode.New(tm),
		IsClusterEnabled:      config.Cluster.Enabled,
		Node:                  clusterNode,
	})
	if err != nil {
		return fmt.Errorf("cannot create checks updater: %w", err)
	}

	// Start the cluster node.
	// Wire membership changes to the updater's reconcile trigger, bring up the
	// gossip transport and join the ring.
	if config.Cluster.Enabled {
		// Dedicated plaintext-HTTP/2 listener for gossip, isolated from the
		// metrics/health server. Mirrors the httpServer Serve/Shutdown pair above.
		route, handler := ringNode.Handler()
		gossipServer := cluster.NewGossipServer(route, handler)

		gossipListener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", net.JoinHostPort("", strconv.Itoa(config.Cluster.ListenPort)))
		if err != nil {
			return fmt.Errorf("listening for cluster gossip: %w", err)
		}

		g.Go(func() error {
			<-ctx.Done()

			timeoutCtx, timeoutCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer timeoutCancel()

			return gossipServer.Shutdown(timeoutCtx)
		})

		g.Go(func() error {
			return gossipServer.Run(gossipListener)
		})

		// On shutdown, leave the cluster gracefully: announce departure so peers
		// take over, then leave. context.Background() lets the drain window govern,
		// bounded by the node's drain timeout.
		g.Go(func() error {
			<-ctx.Done()
			return ringNode.Stop(context.Background())
		})

		g.Go(func() error {
			return ringNode.Start(ctx, checksUpdater.RequestReconcile)
		})
	}

	g.Go(func() error {
		return checksUpdater.Run(ctx)
	})

	adhocHandler, err := adhoc.NewHandler(adhoc.HandlerOpts{
		Conn:             conn,
		Logger:           zl.With().Str("subsystem", "adhoc").Logger(),
		Backoff:          newConnectionBackoff(),
		Publisher:        publisher,
		TenantCh:         tenantCh,
		PromRegisterer:   promRegisterer,
		Features:         features,
		K6Runner:         k6Runner,
		SecretProvider:   secretProvider,
		IsClusterEnabled: config.Cluster.Enabled,
	})
	if err != nil {
		return fmt.Errorf("cannot create ad-hoc checks handler: %w", err)
	}

	g.Go(func() error {
		return adhocHandler.Run(ctx)
	})

	if config.PushTelemetry {
		g.Go(func() error {
			metricsHandler := metamonitoring.NewHandler(metamonitoring.HandlerOpts{
				Logger:    zl.With().Str("subsystem", "metamonitoring").Logger(),
				Registry:  promRegisterer,
				Publisher: publisher,
				Interval:  config.MetricsInterval,
				ProbeCh:   probeCh,
				Instance:  clusterNodeName,
			})

			return metricsHandler.Run(ctx)
		})
	}

	if k6Runner != nil {
		k6VersionsLogger := zl.With().Str("subsystem", "k6versions").Logger()

		k6VersionsHandler, err := k6version.NewHandler(
			k6version.HandlerOpts{
				Logger:   &k6VersionsLogger,
				K6Runner: k6Runner,
				K6Client: synthetic_monitoring.NewK6Client(conn),
			})
		if err != nil {
			return fmt.Errorf("cannot create k6versions handler: %w", err)
		}

		g.Go(func() error {
			return k6VersionsHandler.Handle(ctx)
		})
	}

	return g.Wait()
}

func main() {
	if err := run(os.Args, os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "E: %s\n", err)
		os.Exit(exitFail)
	}
}

func signalHandler(ctx context.Context, logger zerolog.Logger) error {
	sigCh := make(chan os.Signal, 1)

	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)

	select {
	case sig := <-sigCh:
		logger.Info().Str("signal", sig.String()).Msg("shutting down")
		return fmt.Errorf("got signal %s", sig)

	case <-ctx.Done():
		logger.Info().Msg("shutting down")
		return nil
	}
}

func newConnectionBackoff() *backoff.Backoff {
	return &backoff.Backoff{
		Min:    2 * time.Second,
		Max:    30 * time.Second,
		Factor: math.Pow(30./2., 1./8.), // reach the target in ~ 8 steps
		Jitter: true,
	}
}

func validateCIDRs(s string) error {
	if s == "" {
		return nil
	}

	for _, cidr := range strings.Split(s, ",") {
		if _, _, err := net.ParseCIDR(cidr); err != nil {
			return err
		}
	}

	return nil
}

// apiToken trims surrounding whitespace because tokens are often stored in files or secrets with a trailing
// newline, which gRPC rejects in the authorization header.
func apiToken(flagValue Secret) Secret {
	return Secret(strings.TrimSpace(stringFromEnv("API_TOKEN", stringFromEnv("SM_AGENT_API_TOKEN", string(flagValue)))))
}

func stringFromEnv(name string, override string) string {
	if override != "" {
		return override
	}

	return os.Getenv(name)
}

func notifyAboutDeprecatedFeatureFlags(features feature.Collection, zl zerolog.Logger) {
	// k6 is not listed: run enables it by default, so a hint would fire even when the user did not pass it.
	for _, ff := range []string{feature.Traceroute, feature.ProtocolSecrets} {
		if features.IsSet(ff) {
			zl.Warn().Msgf("the `%s` feature is now permanently enabled in the agent, you can remove it from the -features flag without loss of functionality", ff)
		}
	}
}

func setupGoMemLimit(ratio float64) error {
	_, err := memlimit.SetGoMemLimitWithOpts(
		memlimit.WithRatio(ratio),
		memlimit.WithProvider(
			memlimit.ApplyFallback(
				memlimit.FromCgroup, // prefer cgroup limit if available
				memlimit.FromSystem, // fallback to the system's memory
			),
		),
	)
	if err != nil {
		return fmt.Errorf("failed to set GOMEMLIMIT: %w", err)
	}

	return nil
}

type memcachedTLSFlags struct {
	Enabled    bool
	CAFile     string
	CertFile   string
	KeyFile    string
	ServerName string
}

// config returns nil when TLS is disabled. Options without -memcached-tls are
// rejected so that a partial configuration does not silently run plaintext.
func (f memcachedTLSFlags) config() (*cache.MemcachedTLSConfig, error) {
	if !f.Enabled {
		if f.CAFile != "" || f.CertFile != "" || f.KeyFile != "" || f.ServerName != "" {
			return nil, errors.New("-memcached-tls-* flags require -memcached-tls")
		}

		return nil, nil
	}

	return &cache.MemcachedTLSConfig{
		CAFile:     f.CAFile,
		CertFile:   f.CertFile,
		KeyFile:    f.KeyFile,
		ServerName: f.ServerName,
	}, nil
}

func setupCache(ctx context.Context, cacheType cache.Kind, memcachedServers []string, memcachedTLS *cache.MemcachedTLSConfig, localCapacity int, localTTL time.Duration, logger *zerolog.Logger) (cache.Cache, error) {
	// Determine effective cache type with auto mode logic:
	// auto + servers provided -> memcached -> local -> noop
	// auto + no servers -> local -> noop
	effectiveType := cacheType
	if cacheType == cache.KindAuto {
		if len(memcachedServers) > 0 {
			effectiveType = cache.KindMemcached
		} else {
			effectiveType = cache.KindLocal
		}
	}

	if memcachedTLS != nil && (effectiveType != cache.KindMemcached || len(memcachedServers) == 0) {
		logger.Warn().Msg("-memcached-tls is set but the memcached cache is not in use; TLS settings are ignored")
	}

	switch effectiveType {
	case cache.KindMemcached:
		if len(memcachedServers) == 0 {
			logger.Warn().Msg("memcached type selected but no servers configured, falling back to local cache")
			return setupLocalCache(localCapacity, localTTL, logger), nil
		}

		cacheConfig := cache.MemcachedConfig{
			Servers: memcachedServers,
			Logger:  logger.With().Str("subsystem", "cache").Logger(),
			Timeout: 100 * time.Millisecond,
			TLS:     memcachedTLS,
		}

		cacheClient, err := cache.NewMemcachedClient(ctx, cacheConfig)
		if err != nil {
			logger.Warn().
				Err(err).
				Strs("servers", memcachedServers).
				Msg("failed to initialize memcached cache")

			return nil, fmt.Errorf("failed to initialize memcached client: %w", err)
		}

		logger.Info().
			Strs("servers", memcachedServers).
			Msg("memcached cache initialized")

		return cacheClient, nil

	case cache.KindLocal:
		return setupLocalCache(localCapacity, localTTL, logger), nil

	case cache.KindNoop:
		logger.Debug().Msg("noop cache selected")
		return cache.NewNoop(logger.With().Str("subsystem", "cache").Logger()), nil

	default:
		logger.Warn().
			Stringer("type", effectiveType).
			Msg("unknown cache type, falling back to local cache")

		return setupLocalCache(localCapacity, localTTL, logger), nil
	}
}

func setupLocalCache(capacity int, ttl time.Duration, logger *zerolog.Logger) cache.Cache {
	localConfig := cache.LocalConfig{
		MaxCapacity:     capacity,
		InitialCapacity: capacity / 10, // 10% of max as initial capacity
		DefaultTTL:      ttl,
		Logger:          logger.With().Str("subsystem", "cache").Logger(),
	}

	localCache, err := cache.NewLocal(localConfig)
	if err != nil {
		logger.Warn().
			Err(err).
			Int("capacity", capacity).
			Dur("ttl", ttl).
			Msg("failed to initialize local cache, using noop cache")

		return cache.NewNoop(logger.With().Str("subsystem", "cache").Logger())
	}

	logger.Info().
		Int("capacity", capacity).
		Dur("ttl", ttl).
		Msg("local cache initialized")

	return localCache
}
