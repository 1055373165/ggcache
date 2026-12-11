// Package cluster maintains an immutable consistent hash ring snapshot and a
// lock-free multi-connection gRPC pool per peer node.
package cluster

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"

	"github.com/1055373165/ggcache/internal/ring"
	"github.com/1055373165/ggcache/pkg/discovery"
)

// DefaultConnsPerPeer is the default number of HTTP/2 connections maintained
// per remote peer to avoid single-connection frame contention under high QPS.
const DefaultConnsPerPeer = 4

type peerPool struct {
	conns []*grpc.ClientConn
	next  atomic.Uint64
}

func (p *peerPool) pick() *grpc.ClientConn {
	if len(p.conns) == 1 {
		return p.conns[0]
	}
	idx := p.next.Add(1) - 1
	return p.conns[idx%uint64(len(p.conns))]
}

type topology struct {
	ring  *ring.Ring
	pools map[string]*peerPool
}

// Options configures a cluster Manager.
type Options struct {
	// SelfAddr, when non-empty, is always kept in the local ring and never dialed.
	SelfAddr string
	// VirtualNodes is the number of virtual nodes per physical node.
	VirtualNodes int
	// ConnsPerPeer controls how many persistent gRPC connections are opened to
	// each remote peer. Defaults to DefaultConnsPerPeer (4).
	ConnsPerPeer int
	// DialOptions overrides the default gRPC dial options.
	DialOptions []grpc.DialOption
	// Logger defaults to slog.Default().
	Logger *slog.Logger
	// OnPeersChange is called after the peer set is updated.
	OnPeersChange func(peers []string)
}

// Manager tracks cluster peers, the consistent hash ring, and peer gRPC connections.
type Manager struct {
	selfAddr      string
	vnodes        int
	connsPerPeer  int
	dialOpts      []grpc.DialOption
	logger        *slog.Logger
	onPeersChange func([]string)

	topo atomic.Pointer[topology]

	mu          sync.Mutex // serializes topology mutations and Close only
	closed      bool
	cancelWatch context.CancelFunc
	wg          sync.WaitGroup
}

// DefaultTransportDialOptions returns tuned gRPC dial options using creds
// (or insecure credentials when creds is nil).
func DefaultTransportDialOptions(creds credentials.TransportCredentials) []grpc.DialOption {
	if creds == nil {
		creds = insecure.NewCredentials()
	}
	return []grpc.DialOption{
		grpc.WithTransportCredentials(creds),
		grpc.WithInitialWindowSize(1 << 20),
		grpc.WithInitialConnWindowSize(4 << 20),
		grpc.WithReadBufferSize(64 << 10),
		grpc.WithWriteBufferSize(64 << 10),
		grpc.WithKeepaliveParams(keepalive.ClientParameters{
			Time:                30 * time.Second,
			Timeout:             10 * time.Second,
			PermitWithoutStream: true,
		}),
	}
}

// NewManager creates a Manager with an initially empty (or self-only) ring.
func NewManager(opts Options) *Manager {
	if opts.VirtualNodes <= 0 {
		opts.VirtualNodes = ring.DefaultReplicas
	}
	if opts.ConnsPerPeer <= 0 {
		opts.ConnsPerPeer = DefaultConnsPerPeer
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	dialOpts := opts.DialOptions
	if len(dialOpts) == 0 {
		dialOpts = DefaultTransportDialOptions(nil)
	}

	m := &Manager{
		selfAddr:      opts.SelfAddr,
		vnodes:        opts.VirtualNodes,
		connsPerPeer:  opts.ConnsPerPeer,
		dialOpts:      dialOpts,
		logger:        opts.Logger,
		onPeersChange: opts.OnPeersChange,
	}

	var initNodes []string
	if opts.SelfAddr != "" {
		initNodes = []string{opts.SelfAddr}
	}
	m.topo.Store(&topology{
		ring:  ring.New(opts.VirtualNodes, initNodes),
		pools: make(map[string]*peerPool),
	})
	return m
}

// Start performs an initial peer list lookup and starts watching disc for
// membership changes until Close is called or ctx is canceled.
func (m *Manager) Start(ctx context.Context, disc discovery.Discovery) error {
	if disc == nil {
		return nil
	}
	peers, err := disc.List(ctx)
	if err != nil {
		return fmt.Errorf("cluster: initial peer list: %w", err)
	}
	m.UpdatePeers(peers)

	watchCtx, cancel := context.WithCancel(ctx)
	m.mu.Lock()
	m.cancelWatch = cancel
	m.mu.Unlock()

	ch, err := disc.Watch(watchCtx)
	if err != nil {
		cancel()
		return fmt.Errorf("cluster: watch peers: %w", err)
	}

	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		for peers := range ch {
			m.UpdatePeers(peers)
		}
	}()
	return nil
}

// UpdatePeers atomically replaces the consistent hash ring and reconciles
// outbound gRPC connection pools (reusing healthy ones and closing removed ones).
func (m *Manager) UpdatePeers(peers []string) {
	all := slices.Clone(peers)
	if m.selfAddr != "" && !slices.Contains(all, m.selfAddr) {
		all = append(all, m.selfAddr)
	}
	newRing := ring.New(m.vnodes, all)
	normalized := newRing.Nodes()

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}

	cur := m.topo.Load()
	nextPools := make(map[string]*peerPool, len(normalized))
	var toClose []*grpc.ClientConn

	for _, addr := range normalized {
		if addr == m.selfAddr {
			continue
		}
		if pool, ok := cur.pools[addr]; ok {
			nextPools[addr] = pool
			continue
		}
		conns := make([]*grpc.ClientConn, 0, m.connsPerPeer)
		for range m.connsPerPeer {
			conn, err := grpc.NewClient(addr, m.dialOpts...)
			if err != nil {
				m.logger.Warn("failed to create grpc client for peer", "peer", addr, "err", err)
				break
			}
			conns = append(conns, conn)
		}
		if len(conns) > 0 {
			nextPools[addr] = &peerPool{conns: conns}
		}
	}

	for addr, pool := range cur.pools {
		if _, keep := nextPools[addr]; !keep {
			toClose = append(toClose, pool.conns...)
		}
	}

	m.topo.Store(&topology{
		ring:  newRing,
		pools: nextPools,
	})
	m.mu.Unlock()

	for _, conn := range toClose {
		_ = conn.Close()
	}

	if m.onPeersChange != nil {
		m.onPeersChange(normalized)
	}
}

// Owners returns up to n distinct nodes responsible for key (primary first).
func (m *Manager) Owners(key string, n int) []string {
	return m.topo.Load().ring.GetN(key, n)
}

// Primary returns the primary owner of key, or "" if the ring is empty.
func (m *Manager) Primary(key string) string {
	return m.topo.Load().ring.Get(key)
}

// IsOwner reports without heap allocation (for n <= 4) whether self is among
// the n owners of key, and returns the primary owner.
func (m *Manager) IsOwner(key, self string, n int) (bool, string) {
	return m.topo.Load().ring.IsOwner(key, self, n)
}

// Peers returns all nodes currently in the ring.
func (m *Manager) Peers() []string {
	return m.topo.Load().ring.Nodes()
}

// Conn returns a persistent gRPC connection to addr using lock-free round-robin.
func (m *Manager) Conn(addr string) (*grpc.ClientConn, bool) {
	pool, ok := m.topo.Load().pools[addr]
	if !ok || len(pool.conns) == 0 {
		return nil, false
	}
	return pool.pick(), true
}

// Close stops watching membership changes and closes all peer connections.
func (m *Manager) Close() error {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil
	}
	m.closed = true
	cancel := m.cancelWatch
	cur := m.topo.Swap(&topology{
		ring:  ring.New(m.vnodes, nil),
		pools: make(map[string]*peerPool),
	})
	m.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	m.wg.Wait()

	var firstErr error
	for _, pool := range cur.pools {
		for _, conn := range pool.conns {
			if err := conn.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}
