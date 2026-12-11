// Package server implements the ggcache gRPC node (CacheService + PeerService),
// combining sharded local storage, consistent-hash request forwarding,
// LWW multi-replica replication, configurable write quorums, read repair, and TLS.
package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/reflection"
	"google.golang.org/grpc/status"

	ggcachev1 "github.com/1055373165/ggcache/api/ggcache/v1"
	"github.com/1055373165/ggcache/internal/cluster"
	"github.com/1055373165/ggcache/internal/eviction"
	"github.com/1055373165/ggcache/internal/metrics"
	"github.com/1055373165/ggcache/internal/storage"
	"github.com/1055373165/ggcache/pkg/discovery"
	"github.com/1055373165/ggcache/pkg/tlsutil"
)

const (
	forwardedHeader        = "x-ggcache-forwarded"
	defaultMaxBytes        = 64 << 20 // 64 MiB
	defaultMaxKeyBytes     = 1024     // 1 KiB
	defaultMaxValueBytes   = 4 << 20  // 4 MiB
	defaultMaxBatchKeys    = 1000
	defaultReplication     = 2
	defaultWriteQuorum     = 1
	defaultPeerTimeout     = 2 * time.Second
	defaultShutdownTimeout = 5 * time.Second
)

// Config configures a ggcache Server node.
type Config struct {
	// AdvertiseAddr is the address announced in discovery and used in the
	// consistent hash ring. When empty, the listener's bound address is used.
	AdvertiseAddr string

	Backend         storage.Backend
	MaxBytes        int64
	Policy          eviction.Kind
	Shards          int
	CleanupInterval time.Duration
	TombstoneTTL    time.Duration
	MaxKeyBytes     int
	MaxValueBytes   int
	MaxBatchKeys    int

	VirtualNodes      int
	ConnsPerPeer      int
	ReplicationFactor int
	// WriteQuorum is the minimum number of owning nodes (including primary)
	// that must acknowledge a Set or Delete. Values > 1 force synchronous replication.
	WriteQuorum int
	// SyncReplication waits for replica Apply RPCs before acknowledging writes.
	// When false (and WriteQuorum <= 1), replication runs asynchronously.
	SyncReplication bool
	// ReadRepair fetches the full versioned entry from the primary when a
	// replica misses locally and populates the replica before responding.
	ReadRepair  bool
	PeerTimeout time.Duration

	TLS     tlsutil.Config
	PeerTLS tlsutil.Config

	Discovery discovery.Discovery
	Registry  prometheus.Registerer
	Logger    *slog.Logger
	// DialOptions are passed to peer gRPC clients.
	DialOptions []grpc.DialOption
}

// Server is a ggcache cluster node serving CacheService and PeerService.
type Server struct {
	ggcachev1.UnimplementedCacheServiceServer
	ggcachev1.UnimplementedPeerServiceServer

	cfg     Config
	self    string
	logger  *slog.Logger
	store   *storage.Store
	cluster *cluster.Manager
	metrics *metrics.Metrics

	grpcServer *grpc.Server
	health     *health.Server

	asyncWG sync.WaitGroup
}

// New constructs a Server ready to Serve on a net.Listener.
func New(cfg Config) (*Server, error) {
	if cfg.MaxBytes <= 0 {
		cfg.MaxBytes = defaultMaxBytes
	}
	if cfg.Policy == "" {
		cfg.Policy = eviction.ARC
	}
	if cfg.MaxKeyBytes <= 0 {
		cfg.MaxKeyBytes = defaultMaxKeyBytes
	}
	if cfg.MaxValueBytes <= 0 {
		cfg.MaxValueBytes = defaultMaxValueBytes
	}
	if cfg.MaxBatchKeys <= 0 {
		cfg.MaxBatchKeys = defaultMaxBatchKeys
	}
	if cfg.ReplicationFactor <= 0 {
		cfg.ReplicationFactor = defaultReplication
	}
	if cfg.WriteQuorum <= 0 {
		cfg.WriteQuorum = defaultWriteQuorum
	}
	if cfg.PeerTimeout <= 0 {
		cfg.PeerTimeout = defaultPeerTimeout
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}

	s := &Server{
		cfg:    cfg,
		self:   cfg.AdvertiseAddr,
		logger: cfg.Logger,
		health: health.NewServer(),
	}

	var evictCounter func(string)
	store, err := storage.New(storage.Options{
		Backend:         cfg.Backend,
		MaxBytes:        cfg.MaxBytes,
		Policy:          cfg.Policy,
		Shards:          cfg.Shards,
		CleanupInterval: cfg.CleanupInterval,
		TombstoneTTL:    cfg.TombstoneTTL,
		OnEvict: func(key string) {
			if evictCounter != nil {
				evictCounter(key)
			}
		},
	})
	if err != nil {
		return nil, fmt.Errorf("server: init storage: %w", err)
	}
	s.store = store

	dialOpts := slices.Clone(cfg.DialOptions)
	if cfg.PeerTLS.Enabled() {
		creds, err := tlsutil.ClientCredentials(cfg.PeerTLS)
		if err != nil {
			store.Close()
			return nil, fmt.Errorf("server: init peer TLS: %w", err)
		}
		dialOpts = append(dialOpts, cluster.DefaultTransportDialOptions(creds)...)
	}

	srvOpts := []grpc.ServerOption{
		grpc.InitialWindowSize(1 << 20),
		grpc.InitialConnWindowSize(4 << 20),
		grpc.ReadBufferSize(64 << 10),
		grpc.WriteBufferSize(64 << 10),
		grpc.NumStreamWorkers(uint32(runtime.GOMAXPROCS(0))),
		grpc.KeepaliveParams(keepalive.ServerParameters{
			MaxConnectionIdle: 5 * time.Minute,
			Time:              30 * time.Second,
			Timeout:           10 * time.Second,
		}),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
			MinTime:             10 * time.Second,
			PermitWithoutStream: true,
		}),
	}
	if cfg.TLS.Enabled() {
		creds, err := tlsutil.ServerCredentials(cfg.TLS)
		if err != nil {
			store.Close()
			return nil, fmt.Errorf("server: init server TLS: %w", err)
		}
		srvOpts = append(srvOpts, grpc.Creds(creds))
	}

	nodeLabel := cfg.AdvertiseAddr
	if nodeLabel == "" {
		nodeLabel = "local"
	}
	s.metrics = metrics.New(cfg.Registry, nodeLabel, store)
	evictCounter = func(string) { s.metrics.Evictions.Inc() }

	s.cluster = cluster.NewManager(cluster.Options{
		SelfAddr:     cfg.AdvertiseAddr,
		VirtualNodes: cfg.VirtualNodes,
		ConnsPerPeer: cfg.ConnsPerPeer,
		DialOptions:  dialOpts,
		Logger:       cfg.Logger,
		OnPeersChange: func(peers []string) {
			s.metrics.Peers.Set(float64(len(peers)))
			s.logger.Info("cluster ring updated", "self", s.self, "peers", peers)
		},
	})

	s.grpcServer = grpc.NewServer(srvOpts...)
	ggcachev1.RegisterCacheServiceServer(s.grpcServer, s)
	ggcachev1.RegisterPeerServiceServer(s.grpcServer, s)
	healthpb.RegisterHealthServer(s.grpcServer, s.health)
	reflection.Register(s.grpcServer)

	return s, nil
}

// Serve runs the gRPC server, discovery registration, and peer watcher until
// ctx is canceled or an unrecoverable error occurs.
func (s *Server) Serve(ctx context.Context, lis net.Listener) error {
	if s.self == "" {
		s.self = lis.Addr().String()
		s.cluster.UpdatePeers([]string{s.self})
	}

	if s.cfg.Discovery != nil {
		if err := s.cluster.Start(ctx, s.cfg.Discovery); err != nil {
			return fmt.Errorf("server: start cluster manager: %w", err)
		}
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	var regWG sync.WaitGroup
	regErrCh := make(chan error, 1)
	if s.cfg.Discovery != nil {
		regWG.Add(1)
		go func() {
			defer regWG.Done()
			if err := s.cfg.Discovery.Register(runCtx, s.self); err != nil && !errors.Is(err, context.Canceled) {
				s.logger.Error("service registration exited with error", "self", s.self, "err", err)
				regErrCh <- err
			}
		}()
	}

	s.health.SetServingStatus("", healthpb.HealthCheckResponse_SERVING)
	s.logger.Info("ggcache server listening", "addr", lis.Addr().String(), "advertise", s.self, "policy", s.cfg.Policy)

	serveErrCh := make(chan error, 1)
	go func() {
		if err := s.grpcServer.Serve(lis); err != nil && !errors.Is(err, grpc.ErrServerStopped) {
			serveErrCh <- err
		}
		close(serveErrCh)
	}()

	var retErr error
	select {
	case <-ctx.Done():
	case err := <-regErrCh:
		retErr = err
	case err := <-serveErrCh:
		retErr = err
	}

	// Graceful shutdown: mark not serving, deregister, drain RPCs, close resources.
	s.health.SetServingStatus("", healthpb.HealthCheckResponse_NOT_SERVING)
	cancel()
	regWG.Wait()

	stopped := make(chan struct{})
	go func() {
		s.grpcServer.GracefulStop()
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(defaultShutdownTimeout):
		s.grpcServer.Stop()
	}

	s.asyncWG.Wait()
	_ = s.cluster.Close()
	s.store.Close()
	return retErr
}

// Get retrieves a value by key, serving locally when this node is an owner or
// forwarding to an owning peer otherwise.
func (s *Server) Get(ctx context.Context, req *ggcachev1.GetRequest) (*ggcachev1.GetResponse, error) {
	start := time.Now()
	resp, err := s.handleGet(ctx, req)
	s.observe("get", start, err)
	return resp, err
}

func (s *Server) handleGet(ctx context.Context, req *ggcachev1.GetRequest) (*ggcachev1.GetResponse, error) {
	key := req.GetKey()
	if err := s.validateKey(key); err != nil {
		return nil, err
	}

	forwarded := isForwarded(ctx)
	isOwner, primary := s.cluster.IsOwner(key, s.self, s.cfg.ReplicationFactor)
	if primary == "" || forwarded || isOwner {
		if val, ok := s.store.Get(key); ok {
			s.metrics.Hits.Inc()
			return &ggcachev1.GetResponse{Found: true, Value: val}, nil
		}
		// Non-primary replica missed locally: check primary (and repair if enabled).
		if !forwarded && primary != "" && primary != s.self {
			if s.cfg.ReadRepair {
				if resp, ok := s.repairFromPrimary(ctx, primary, key); ok {
					return resp, nil
				}
			} else if resp, err := s.forwardGet(ctx, primary, key); err == nil {
				return resp, nil
			}
		}
		s.metrics.Misses.Inc()
		return &ggcachev1.GetResponse{Found: false}, nil
	}

	// Not an owner: forward to primary, falling back to replicas on transport error.
	owners := s.cluster.Owners(key, s.cfg.ReplicationFactor)
	var lastErr error
	for _, owner := range owners {
		resp, err := s.forwardGet(ctx, owner, key)
		if err == nil {
			return resp, nil
		}
		lastErr = err
	}
	return nil, status.Errorf(codes.Unavailable, "all owners unreachable for key %q: %v", key, lastErr)
}

func (s *Server) repairFromPrimary(ctx context.Context, primary, key string) (*ggcachev1.GetResponse, bool) {
	conn, ok := s.cluster.Conn(primary)
	if !ok {
		return nil, false
	}
	fctx, cancel := context.WithTimeout(ctx, s.cfg.PeerTimeout)
	defer cancel()
	resp, err := ggcachev1.NewPeerServiceClient(conn).Fetch(fctx, &ggcachev1.FetchRequest{Key: key})
	if err != nil || !resp.GetFound() || resp.GetEntry() == nil {
		return nil, false
	}
	pe := resp.GetEntry()
	s.store.Apply(&eviction.Entry{
		Key:       pe.GetKey(),
		Value:     pe.GetValue(),
		Version:   pe.GetVersion(),
		ExpireAt:  pe.GetExpireAtUnixNano(),
		Tombstone: pe.GetTombstone(),
	})
	s.metrics.ReadRepairs.Inc()
	return &ggcachev1.GetResponse{Found: true, Value: pe.GetValue()}, true
}

func (s *Server) forwardGet(ctx context.Context, peer, key string) (*ggcachev1.GetResponse, error) {
	conn, ok := s.cluster.Conn(peer)
	if !ok {
		return nil, fmt.Errorf("no connection to peer %s", peer)
	}
	s.metrics.Forwards.WithLabelValues("get").Inc()
	fctx, cancel := s.peerContext(ctx)
	defer cancel()
	return ggcachev1.NewCacheServiceClient(conn).Get(fctx, &ggcachev1.GetRequest{Key: key})
}

// BatchGet retrieves multiple keys in parallel across the owning peers, with
// replica fallback when a peer fails.
func (s *Server) BatchGet(ctx context.Context, req *ggcachev1.BatchGetRequest) (*ggcachev1.BatchGetResponse, error) {
	start := time.Now()
	resp, err := s.handleBatchGet(ctx, req)
	s.observe("batch_get", start, err)
	return resp, err
}

func (s *Server) handleBatchGet(ctx context.Context, req *ggcachev1.BatchGetRequest) (*ggcachev1.BatchGetResponse, error) {
	keys := req.GetKeys()
	if len(keys) == 0 {
		return &ggcachev1.BatchGetResponse{Values: map[string][]byte{}}, nil
	}
	if len(keys) > s.cfg.MaxBatchKeys {
		return nil, status.Errorf(codes.InvalidArgument, "batch size %d exceeds max_batch_keys %d", len(keys), s.cfg.MaxBatchKeys)
	}

	forwarded := isForwarded(ctx)
	localKeys := make([]string, 0, len(keys))
	pending := make([]string, 0, len(keys))
	ownersByKey := make(map[string][]string, len(keys))

	for _, k := range keys {
		if err := s.validateKey(k); err != nil {
			return nil, err
		}
		owners := s.cluster.Owners(k, s.cfg.ReplicationFactor)
		if len(owners) == 0 || forwarded || slices.Contains(owners, s.self) {
			localKeys = append(localKeys, k)
		} else {
			ownersByKey[k] = owners
			pending = append(pending, k)
		}
	}

	values := make(map[string][]byte, len(keys))
	var mu sync.Mutex

	for _, k := range localKeys {
		if val, ok := s.store.Get(k); ok {
			s.metrics.Hits.Inc()
			values[k] = val
		} else {
			s.metrics.Misses.Inc()
		}
	}

	for round := 0; len(pending) > 0 && round < s.cfg.ReplicationFactor; round++ {
		byPeer := make(map[string][]string)
		for _, k := range pending {
			owners := ownersByKey[k]
			if round < len(owners) {
				byPeer[owners[round]] = append(byPeer[owners[round]], k)
			}
		}
		if len(byPeer) == 0 {
			break
		}

		var (
			wg          sync.WaitGroup
			nextPending []string
		)
		for peer, pkeys := range byPeer {
			wg.Add(1)
			go func(peer string, pkeys []string) {
				defer wg.Done()
				conn, ok := s.cluster.Conn(peer)
				if !ok {
					mu.Lock()
					nextPending = append(nextPending, pkeys...)
					mu.Unlock()
					return
				}
				s.metrics.Forwards.WithLabelValues("batch_get").Inc()
				fctx, cancel := s.peerContext(ctx)
				defer cancel()
				resp, err := ggcachev1.NewCacheServiceClient(conn).BatchGet(fctx, &ggcachev1.BatchGetRequest{Keys: pkeys})
				mu.Lock()
				defer mu.Unlock()
				if err != nil {
					s.logger.Warn("batch_get forward failed", "peer", peer, "err", err)
					nextPending = append(nextPending, pkeys...)
					return
				}
				for k, v := range resp.GetValues() {
					values[k] = v
				}
			}(peer, pkeys)
		}
		wg.Wait()
		pending = nextPending
	}

	return &ggcachev1.BatchGetResponse{Values: values}, nil
}

// Set stores a key-value pair on its primary owner and replicates to secondary owners.
func (s *Server) Set(ctx context.Context, req *ggcachev1.SetRequest) (*ggcachev1.SetResponse, error) {
	start := time.Now()
	resp, err := s.handleSet(ctx, req)
	s.observe("set", start, err)
	return resp, err
}

func (s *Server) handleSet(ctx context.Context, req *ggcachev1.SetRequest) (*ggcachev1.SetResponse, error) {
	key := req.GetKey()
	if err := s.validateKey(key); err != nil {
		return nil, err
	}
	if err := s.validateValue(req.GetValue()); err != nil {
		return nil, err
	}
	var ttl time.Duration
	if req.GetTtl() != nil {
		ttl = req.GetTtl().AsDuration()
		if ttl < 0 {
			return nil, status.Error(codes.InvalidArgument, "ttl must not be negative")
		}
	}

	owners := s.cluster.Owners(key, s.cfg.ReplicationFactor)
	if len(owners) == 0 || isForwarded(ctx) || owners[0] == s.self {
		entry := s.store.Set(key, req.GetValue(), ttl)
		if err := s.replicate(ctx, owners, entry); err != nil {
			return nil, err
		}
		return &ggcachev1.SetResponse{}, nil
	}

	// Forward to primary owner; if primary is unreachable, try remaining owners.
	var lastErr error
	for _, owner := range owners {
		if owner == s.self {
			entry := s.store.Set(key, req.GetValue(), ttl)
			if err := s.replicate(ctx, owners, entry); err != nil {
				return nil, err
			}
			return &ggcachev1.SetResponse{}, nil
		}
		conn, ok := s.cluster.Conn(owner)
		if !ok {
			continue
		}
		s.metrics.Forwards.WithLabelValues("set").Inc()
		fctx, cancel := s.peerContext(ctx)
		resp, err := ggcachev1.NewCacheServiceClient(conn).Set(fctx, req)
		cancel()
		if err == nil {
			return resp, nil
		}
		lastErr = err
		s.logger.Warn("set forward failed, trying next owner", "peer", owner, "err", err)
	}
	return nil, status.Errorf(codes.Unavailable, "no reachable owner for key %q: %v", key, lastErr)
}

// Delete removes a key by writing a versioned tombstone on the primary and
// replicating it to secondary owners.
func (s *Server) Delete(ctx context.Context, req *ggcachev1.DeleteRequest) (*ggcachev1.DeleteResponse, error) {
	start := time.Now()
	resp, err := s.handleDelete(ctx, req)
	s.observe("delete", start, err)
	return resp, err
}

func (s *Server) handleDelete(ctx context.Context, req *ggcachev1.DeleteRequest) (*ggcachev1.DeleteResponse, error) {
	key := req.GetKey()
	if err := s.validateKey(key); err != nil {
		return nil, err
	}

	owners := s.cluster.Owners(key, s.cfg.ReplicationFactor)
	if len(owners) == 0 || isForwarded(ctx) || owners[0] == s.self {
		entry := s.store.Delete(key)
		if err := s.replicate(ctx, owners, entry); err != nil {
			return nil, err
		}
		return &ggcachev1.DeleteResponse{}, nil
	}

	var lastErr error
	for _, owner := range owners {
		if owner == s.self {
			entry := s.store.Delete(key)
			if err := s.replicate(ctx, owners, entry); err != nil {
				return nil, err
			}
			return &ggcachev1.DeleteResponse{}, nil
		}
		conn, ok := s.cluster.Conn(owner)
		if !ok {
			continue
		}
		s.metrics.Forwards.WithLabelValues("delete").Inc()
		fctx, cancel := s.peerContext(ctx)
		resp, err := ggcachev1.NewCacheServiceClient(conn).Delete(fctx, req)
		cancel()
		if err == nil {
			return resp, nil
		}
		lastErr = err
		s.logger.Warn("delete forward failed, trying next owner", "peer", owner, "err", err)
	}
	return nil, status.Errorf(codes.Unavailable, "no reachable owner for key %q: %v", key, lastErr)
}

// Apply receives replicated mutations from peer nodes and applies them using LWW.
func (s *Server) Apply(_ context.Context, req *ggcachev1.ApplyRequest) (*ggcachev1.ApplyResponse, error) {
	start := time.Now()
	for _, pe := range req.GetEntries() {
		s.store.Apply(&eviction.Entry{
			Key:       pe.GetKey(),
			Value:     pe.GetValue(),
			Version:   pe.GetVersion(),
			ExpireAt:  pe.GetExpireAtUnixNano(),
			Tombstone: pe.GetTombstone(),
		})
	}
	s.observe("apply", start, nil)
	return &ggcachev1.ApplyResponse{}, nil
}

// Fetch returns the full versioned entry for key so replicas can perform read repair.
func (s *Server) Fetch(_ context.Context, req *ggcachev1.FetchRequest) (*ggcachev1.FetchResponse, error) {
	start := time.Now()
	key := req.GetKey()
	if err := s.validateKey(key); err != nil {
		s.observe("fetch", start, err)
		return nil, err
	}
	entry, ok := s.store.GetEntry(key)
	s.observe("fetch", start, nil)
	if !ok {
		return &ggcachev1.FetchResponse{Found: false}, nil
	}
	return &ggcachev1.FetchResponse{
		Found: true,
		Entry: &ggcachev1.Entry{
			Key:              entry.Key,
			Value:            entry.Value,
			Version:          entry.Version,
			ExpireAtUnixNano: entry.ExpireAt,
			Tombstone:        entry.Tombstone,
		},
	}, nil
}

func (s *Server) replicate(ctx context.Context, owners []string, entry *eviction.Entry) error {
	quorum := s.cfg.WriteQuorum
	var acks atomic.Int32
	acks.Store(1) // local node already applied the mutation

	var replicas []string
	for _, peer := range owners {
		if peer != s.self {
			replicas = append(replicas, peer)
		}
	}
	if len(replicas) == 0 {
		if quorum > 1 {
			return status.Errorf(codes.Unavailable, "write quorum not met: got 1/%d acks", quorum)
		}
		return nil
	}

	pbEntry := &ggcachev1.Entry{
		Key:              entry.Key,
		Value:            entry.Value,
		Version:          entry.Version,
		ExpireAtUnixNano: entry.ExpireAt,
		Tombstone:        entry.Tombstone,
	}
	req := &ggcachev1.ApplyRequest{Entries: []*ggcachev1.Entry{pbEntry}}

	send := func(peer string, baseCtx context.Context) {
		conn, ok := s.cluster.Conn(peer)
		if !ok {
			s.metrics.Replications.WithLabelValues("error").Inc()
			return
		}
		rctx, cancel := context.WithTimeout(baseCtx, s.cfg.PeerTimeout)
		defer cancel()
		if _, err := ggcachev1.NewPeerServiceClient(conn).Apply(rctx, req); err != nil {
			s.metrics.Replications.WithLabelValues("error").Inc()
			s.logger.Warn("replication failed", "peer", peer, "key", entry.Key, "err", err)
			return
		}
		acks.Add(1)
		s.metrics.Replications.WithLabelValues("ok").Inc()
	}

	if s.cfg.SyncReplication || quorum > 1 {
		var wg sync.WaitGroup
		for _, peer := range replicas {
			wg.Add(1)
			go func(peer string) {
				defer wg.Done()
				send(peer, ctx)
			}(peer)
		}
		wg.Wait()
		if quorum > 1 && int(acks.Load()) < quorum {
			return status.Errorf(codes.Unavailable, "write quorum not met: got %d/%d acks", acks.Load(), quorum)
		}
		return nil
	}

	for _, peer := range replicas {
		s.asyncWG.Add(1)
		go func(peer string) {
			defer s.asyncWG.Done()
			send(peer, context.Background())
		}(peer)
	}
	return nil
}

func (s *Server) validateKey(key string) error {
	if key == "" {
		return status.Error(codes.InvalidArgument, "key must not be empty")
	}
	if len(key) > s.cfg.MaxKeyBytes {
		return status.Errorf(codes.InvalidArgument, "key length %d exceeds max_key_bytes %d", len(key), s.cfg.MaxKeyBytes)
	}
	return nil
}

func (s *Server) validateValue(val []byte) error {
	if len(val) > s.cfg.MaxValueBytes {
		return status.Errorf(codes.InvalidArgument, "value length %d exceeds max_value_bytes %d", len(val), s.cfg.MaxValueBytes)
	}
	return nil
}

func (s *Server) peerContext(ctx context.Context) (context.Context, context.CancelFunc) {
	pctx := metadata.AppendToOutgoingContext(ctx, forwardedHeader, "1")
	return context.WithTimeout(pctx, s.cfg.PeerTimeout)
}

func isForwarded(ctx context.Context) bool {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return false
	}
	return len(md.Get(forwardedHeader)) > 0
}

func (s *Server) observe(op string, start time.Time, err error) {
	s.metrics.Observe(op, time.Since(start), err)
}
