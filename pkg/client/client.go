// Package client provides a topology-aware gRPC client for ggcache.
// It maintains a local consistent hash ring synced with Discovery and routes
// every request directly to the owning node, with automatic failover to replicas.
package client

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/types/known/durationpb"

	ggcachev1 "github.com/1055373165/ggcache/api/ggcache/v1"
	"github.com/1055373165/ggcache/internal/cluster"
	"github.com/1055373165/ggcache/pkg/discovery"
	"github.com/1055373165/ggcache/pkg/tlsutil"
)

const (
	defaultReplicationFactor = 2
	defaultRequestTimeout    = 2 * time.Second
)

// ErrNoPeers is returned when the cluster ring has no known nodes.
var ErrNoPeers = errors.New("client: no available cache peers")

// Options configures a smart ggcache Client.
type Options struct {
	// Discovery supplies the active cluster peers. Required unless StaticPeers is set.
	Discovery discovery.Discovery
	// StaticPeers is a shorthand for discovery.NewStatic(StaticPeers...).
	StaticPeers []string
	// ReplicationFactor controls how many owners to try on failover. Defaults to 2.
	ReplicationFactor int
	// VirtualNodes must match the server ring configuration. Defaults to 128.
	VirtualNodes int
	// ConnsPerPeer controls how many persistent gRPC connections are opened to
	// each peer. Defaults to 4.
	ConnsPerPeer int
	// RequestTimeout is applied when the caller's context has no deadline.
	RequestTimeout time.Duration
	// TLS enables TLS / mTLS when configured. Ignored if DialOptions is set.
	TLS tlsutil.Config
	// DialOptions overrides the default gRPC dial options.
	DialOptions []grpc.DialOption
}

// Client is a concurrency-safe, topology-aware ggcache client.
type Client struct {
	cluster           *cluster.Manager
	disc              discovery.Discovery
	ownsDisc          bool
	replicationFactor int
	requestTimeout    time.Duration
}

// New creates a Client and synchronizes its initial hash ring from Discovery.
func New(ctx context.Context, opts Options) (*Client, error) {
	disc := opts.Discovery
	ownsDisc := false
	if disc == nil {
		if len(opts.StaticPeers) == 0 {
			return nil, errors.New("client: either Discovery or StaticPeers must be provided")
		}
		disc = discovery.NewStatic(opts.StaticPeers...)
		ownsDisc = true
	}

	rf := opts.ReplicationFactor
	if rf <= 0 {
		rf = defaultReplicationFactor
	}
	timeout := opts.RequestTimeout
	if timeout <= 0 {
		timeout = defaultRequestTimeout
	}

	dialOpts := slices.Clone(opts.DialOptions)
	if opts.TLS.Enabled() {
		creds, err := tlsutil.ClientCredentials(opts.TLS)
		if err != nil {
			if ownsDisc {
				_ = disc.Close()
			}
			return nil, fmt.Errorf("client: init TLS: %w", err)
		}
		dialOpts = append(dialOpts, cluster.DefaultTransportDialOptions(creds)...)
	}

	mgr := cluster.NewManager(cluster.Options{
		VirtualNodes: opts.VirtualNodes,
		ConnsPerPeer: opts.ConnsPerPeer,
		DialOptions:  dialOpts,
	})
	if err := mgr.Start(ctx, disc); err != nil {
		if ownsDisc {
			_ = disc.Close()
		}
		return nil, fmt.Errorf("client: start cluster manager: %w", err)
	}

	return &Client{
		cluster:           mgr,
		disc:              disc,
		ownsDisc:          ownsDisc,
		replicationFactor: rf,
		requestTimeout:    timeout,
	}, nil
}

// Close shuts down the discovery watcher and closes all peer connections.
func (c *Client) Close() error {
	err := c.cluster.Close()
	if c.ownsDisc {
		if derr := c.disc.Close(); derr != nil && err == nil {
			err = derr
		}
	}
	return err
}

// Peers returns the nodes currently known to the client.
func (c *Client) Peers() []string {
	return c.cluster.Peers()
}

// Get fetches key directly from its primary owner, falling back to replicas on
// transport failure.
func (c *Client) Get(ctx context.Context, key string) ([]byte, bool, error) {
	if key == "" {
		return nil, false, errors.New("client: key must not be empty")
	}
	primary := c.cluster.Primary(key)
	if primary == "" {
		return nil, false, ErrNoPeers
	}

	req := &ggcachev1.GetRequest{Key: key}
	var lastErr error
	if conn, ok := c.cluster.Conn(primary); ok {
		rctx, cancel := c.withTimeout(ctx)
		resp, err := ggcachev1.NewCacheServiceClient(conn).Get(rctx, req)
		cancel()
		if err == nil {
			return resp.GetValue(), resp.GetFound(), nil
		}
		lastErr = err
	}

	if c.replicationFactor > 1 {
		for _, peer := range c.cluster.Owners(key, c.replicationFactor) {
			if peer == primary {
				continue
			}
			conn, ok := c.cluster.Conn(peer)
			if !ok {
				continue
			}
			rctx, cancel := c.withTimeout(ctx)
			resp, err := ggcachev1.NewCacheServiceClient(conn).Get(rctx, req)
			cancel()
			if err == nil {
				return resp.GetValue(), resp.GetFound(), nil
			}
			lastErr = err
		}
	}
	return nil, false, fmt.Errorf("client: get %q failed: %w", key, lastErr)
}

// BatchGet partitions keys by primary owner and fetches them in parallel,
// failing over failed key groups to secondary replicas.
func (c *Client) BatchGet(ctx context.Context, keys []string) (map[string][]byte, error) {
	if len(keys) == 0 {
		return map[string][]byte{}, nil
	}
	if len(c.cluster.Peers()) == 0 {
		return nil, ErrNoPeers
	}

	pending := make([]string, 0, len(keys))
	ownersByKey := make(map[string][]string, len(keys))
	for _, k := range keys {
		if k == "" {
			continue
		}
		if _, seen := ownersByKey[k]; seen {
			continue
		}
		owners := c.cluster.Owners(k, c.replicationFactor)
		if len(owners) == 0 {
			continue
		}
		ownersByKey[k] = owners
		pending = append(pending, k)
	}

	var (
		mu       sync.Mutex
		lastErr  error
		result   = make(map[string][]byte, len(pending))
	)

	for round := 0; len(pending) > 0 && round < c.replicationFactor; round++ {
		byPeer := make(map[string][]string)
		var unrecoverable []string
		for _, k := range pending {
			owners := ownersByKey[k]
			if round < len(owners) {
				byPeer[owners[round]] = append(byPeer[owners[round]], k)
			} else {
				unrecoverable = append(unrecoverable, k)
			}
		}
		if len(byPeer) == 0 {
			pending = unrecoverable
			break
		}

		var (
			wg          sync.WaitGroup
			nextPending = unrecoverable
		)
		for peer, pkeys := range byPeer {
			wg.Add(1)
			go func(peer string, pkeys []string) {
				defer wg.Done()
				conn, ok := c.cluster.Conn(peer)
				if !ok {
					mu.Lock()
					lastErr = fmt.Errorf("client: no connection to peer %s", peer)
					nextPending = append(nextPending, pkeys...)
					mu.Unlock()
					return
				}
				rctx, cancel := c.withTimeout(ctx)
				resp, err := ggcachev1.NewCacheServiceClient(conn).BatchGet(rctx, &ggcachev1.BatchGetRequest{Keys: pkeys})
				cancel()
				mu.Lock()
				defer mu.Unlock()
				if err != nil {
					lastErr = err
					nextPending = append(nextPending, pkeys...)
					return
				}
				for k, v := range resp.GetValues() {
					result[k] = v
				}
			}(peer, pkeys)
		}
		wg.Wait()
		pending = nextPending
	}

	if len(pending) > 0 {
		return result, fmt.Errorf("client: batch_get failed for %d key(s): %w", len(pending), lastErr)
	}
	return result, nil
}

// Set writes key and value with an optional ttl (zero means never expires) to
// the key's primary owner, falling back to replicas on transport failure.
func (c *Client) Set(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	if key == "" {
		return errors.New("client: key must not be empty")
	}
	if ttl < 0 {
		return errors.New("client: ttl must not be negative")
	}
	primary := c.cluster.Primary(key)
	if primary == "" {
		return ErrNoPeers
	}

	req := &ggcachev1.SetRequest{Key: key, Value: value}
	if ttl > 0 {
		req.Ttl = durationpb.New(ttl)
	}

	var lastErr error
	if conn, ok := c.cluster.Conn(primary); ok {
		rctx, cancel := c.withTimeout(ctx)
		_, err := ggcachev1.NewCacheServiceClient(conn).Set(rctx, req)
		cancel()
		if err == nil {
			return nil
		}
		lastErr = err
	}

	if c.replicationFactor > 1 {
		for _, peer := range c.cluster.Owners(key, c.replicationFactor) {
			if peer == primary {
				continue
			}
			conn, ok := c.cluster.Conn(peer)
			if !ok {
				continue
			}
			rctx, cancel := c.withTimeout(ctx)
			_, err := ggcachev1.NewCacheServiceClient(conn).Set(rctx, req)
			cancel()
			if err == nil {
				return nil
			}
			lastErr = err
		}
	}
	return fmt.Errorf("client: set %q failed: %w", key, lastErr)
}

// Delete removes key via its primary owner, falling back to replicas on
// transport failure.
func (c *Client) Delete(ctx context.Context, key string) error {
	if key == "" {
		return errors.New("client: key must not be empty")
	}
	primary := c.cluster.Primary(key)
	if primary == "" {
		return ErrNoPeers
	}

	req := &ggcachev1.DeleteRequest{Key: key}
	var lastErr error
	if conn, ok := c.cluster.Conn(primary); ok {
		rctx, cancel := c.withTimeout(ctx)
		_, err := ggcachev1.NewCacheServiceClient(conn).Delete(rctx, req)
		cancel()
		if err == nil {
			return nil
		}
		lastErr = err
	}

	if c.replicationFactor > 1 {
		for _, peer := range c.cluster.Owners(key, c.replicationFactor) {
			if peer == primary {
				continue
			}
			conn, ok := c.cluster.Conn(peer)
			if !ok {
				continue
			}
			rctx, cancel := c.withTimeout(ctx)
			_, err := ggcachev1.NewCacheServiceClient(conn).Delete(rctx, req)
			cancel()
			if err == nil {
				return nil
			}
			lastErr = err
		}
	}
	return fmt.Errorf("client: delete %q failed: %w", key, lastErr)
}

func (c *Client) withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, c.requestTimeout)
}
