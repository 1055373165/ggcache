// Command ggcache runs a single ggcache distributed cache node.
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net"
	"net/http"
	"net/http/pprof"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/1055373165/ggcache/internal/config"
	"github.com/1055373165/ggcache/internal/eviction"
	"github.com/1055373165/ggcache/internal/server"
	"github.com/1055373165/ggcache/internal/storage"
	"github.com/1055373165/ggcache/pkg/discovery"
)

func main() {
	var (
		configPath    = flag.String("config", "", "path to YAML config file")
		addr          = flag.String("addr", "", "gRPC listen address (e.g. :9001)")
		advertiseAddr = flag.String("advertise", "", "address registered in discovery (defaults to -addr)")
		backendFlag   = flag.String("backend", "", "storage backend: standard | arena")
		policyFlag    = flag.String("policy", "", "eviction policy: lru | lfu | fifo | arc")
		maxBytes      = flag.Int64("max-bytes", 0, "local memory budget in bytes")
		replicas      = flag.Int("replication-factor", 0, "number of replicas per key")
		connsPerPeer  = flag.Int("conns-per-peer", 0, "persistent gRPC connections per peer")
		writeQuorum   = flag.Int("write-quorum", 0, "minimum replica acks for writes")
		readRepair    = flag.Bool("read-repair", true, "repair stale replicas from primary on read miss")
		discType      = flag.String("discovery", "", "discovery backend: static | etcd")
		etcdEndpoints = flag.String("etcd-endpoints", "", "comma-separated etcd endpoints")
		staticPeers   = flag.String("peers", "", "comma-separated static peer addresses")
		tlsCert       = flag.String("tls-cert", "", "TLS server certificate file")
		tlsKey        = flag.String("tls-key", "", "TLS server private key file")
		tlsCA         = flag.String("tls-ca", "", "TLS CA certificate file (enables mTLS)")
		metricsAddr   = flag.String("metrics-addr", "", "Prometheus metrics listen address (e.g. :2112)")
		pprofAddr     = flag.String("pprof-addr", "", "pprof listen address (e.g. 127.0.0.1:6060)")
		logLevel      = flag.String("log-level", "", "log level: debug | info | warn | error")
	)
	flag.Parse()

	cfg, err := config.Load(*configPath)
	if err != nil {
		slog.Error("failed to load config", "err", err)
		os.Exit(1)
	}

	// Command-line flags override YAML values when explicitly provided.
	if *addr != "" {
		cfg.Server.Addr = *addr
	}
	if *advertiseAddr != "" {
		cfg.Server.AdvertiseAddr = *advertiseAddr
	}
	if *backendFlag != "" {
		cfg.Cache.Backend = *backendFlag
	}
	if *policyFlag != "" {
		cfg.Cache.Policy = *policyFlag
	}
	if *maxBytes > 0 {
		cfg.Cache.MaxBytes = *maxBytes
	}
	if *replicas > 0 {
		cfg.Cluster.ReplicationFactor = *replicas
	}
	if *connsPerPeer > 0 {
		cfg.Cluster.ConnsPerPeer = *connsPerPeer
	}
	if *writeQuorum > 0 {
		cfg.Cluster.WriteQuorum = *writeQuorum
	}
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "read-repair" {
			cfg.Cluster.ReadRepair = *readRepair
		}
	})
	if *tlsCert != "" {
		cfg.Server.TLS.CertFile = *tlsCert
	}
	if *tlsKey != "" {
		cfg.Server.TLS.KeyFile = *tlsKey
	}
	if *tlsCA != "" {
		cfg.Server.TLS.CAFile = *tlsCA
	}
	if *discType != "" {
		cfg.Discovery.Type = *discType
	}
	if *etcdEndpoints != "" {
		cfg.Discovery.Endpoints = splitCSV(*etcdEndpoints)
	}
	if *staticPeers != "" {
		cfg.Discovery.StaticPeers = splitCSV(*staticPeers)
	}
	if *metricsAddr != "" {
		cfg.Metrics.Addr = *metricsAddr
	}
	if *pprofAddr != "" {
		cfg.Pprof.Addr = *pprofAddr
	}
	if *logLevel != "" {
		cfg.LogLevel = *logLevel
	}

	logger := newLogger(cfg.LogLevel)
	slog.SetDefault(logger)

	backend, err := storage.ParseBackend(cfg.Cache.Backend)
	if err != nil {
		logger.Error("invalid storage backend", "backend", cfg.Cache.Backend, "err", err)
		os.Exit(1)
	}

	policy, err := eviction.ParseKind(cfg.Cache.Policy)
	if err != nil {
		logger.Error("invalid eviction policy", "policy", cfg.Cache.Policy, "err", err)
		os.Exit(1)
	}

	disc, err := buildDiscovery(cfg.Discovery)
	if err != nil {
		logger.Error("failed to initialize discovery", "err", err)
		os.Exit(1)
	}
	defer func() { _ = disc.Close() }()

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Optional observability servers (Prometheus /metrics and net/http/pprof).
	if cfg.Metrics.Addr != "" {
		startAdminServer(ctx, logger, "metrics", cfg.Metrics.Addr, func(mux *http.ServeMux) {
			mux.Handle("/metrics", promhttp.Handler())
		})
	}
	if cfg.Pprof.Addr != "" {
		startAdminServer(ctx, logger, "pprof", cfg.Pprof.Addr, func(mux *http.ServeMux) {
			mux.HandleFunc("/debug/pprof/", pprof.Index)
			mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
			mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
			mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
			mux.HandleFunc("/debug/pprof/trace", pprof.Trace)
		})
	}

	lis, err := net.Listen("tcp", cfg.Server.Addr)
	if err != nil {
		logger.Error("failed to listen", "addr", cfg.Server.Addr, "err", err)
		os.Exit(1)
	}

	srv, err := server.New(server.Config{
		AdvertiseAddr:     cfg.Server.AdvertiseAddr,
		Backend:           backend,
		MaxBytes:          cfg.Cache.MaxBytes,
		Policy:            policy,
		Shards:            cfg.Cache.Shards,
		CleanupInterval:   cfg.Cache.CleanupInterval,
		TombstoneTTL:      cfg.Cache.TombstoneTTL,
		MaxKeyBytes:       cfg.Cache.MaxKeyBytes,
		MaxValueBytes:     cfg.Cache.MaxValueBytes,
		MaxBatchKeys:      cfg.Cache.MaxBatchKeys,
		VirtualNodes:      cfg.Cluster.VirtualNodes,
		ConnsPerPeer:      cfg.Cluster.ConnsPerPeer,
		ReplicationFactor: cfg.Cluster.ReplicationFactor,
		WriteQuorum:       cfg.Cluster.WriteQuorum,
		SyncReplication:   cfg.Cluster.SyncReplication,
		ReadRepair:        cfg.Cluster.ReadRepair,
		PeerTimeout:       cfg.Cluster.PeerTimeout,
		TLS:               cfg.Server.TLS,
		PeerTLS:           cfg.Cluster.PeerTLS,
		Discovery:         disc,
		Registry:          prometheus.DefaultRegisterer,
		Logger:            logger,
	})
	if err != nil {
		logger.Error("failed to create server", "err", err)
		os.Exit(1)
	}

	if err := srv.Serve(ctx, lis); err != nil {
		logger.Error("server exited with error", "err", err)
		os.Exit(1)
	}
	logger.Info("ggcache server stopped cleanly")
}

func buildDiscovery(cfg config.DiscoveryConfig) (discovery.Discovery, error) {
	switch strings.ToLower(cfg.Type) {
	case "", "static":
		return discovery.NewStatic(cfg.StaticPeers...), nil
	case "etcd":
		return discovery.NewEtcd(discovery.EtcdConfig{
			Endpoints:   cfg.Endpoints,
			ServiceName: cfg.ServiceName,
			LeaseTTL:    cfg.LeaseTTL,
		})
	default:
		return nil, errors.New("unsupported discovery type: " + cfg.Type)
	}
}

func startAdminServer(ctx context.Context, logger *slog.Logger, name, addr string, mount func(*http.ServeMux)) {
	mux := http.NewServeMux()
	mount(mux)
	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		logger.Info("starting admin server", "name", name, "addr", addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("admin server failed", "name", name, "err", err)
		}
	}()
	go func() {
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
	}()
}

func newLogger(level string) *slog.Logger {
	var lvl slog.Level
	switch strings.ToLower(level) {
	case "debug":
		lvl = slog.LevelDebug
	case "warn":
		lvl = slog.LevelWarn
	case "error":
		lvl = slog.LevelError
	default:
		lvl = slog.LevelInfo
	}
	return slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: lvl}))
}

func splitCSV(s string) []string {
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}
