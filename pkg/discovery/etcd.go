package discovery

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	clientv3 "go.etcd.io/etcd/client/v3"
	"go.etcd.io/etcd/client/v3/naming/endpoints"
)

const (
	defaultEtcdDialTimeout = 5 * time.Second
	defaultLeaseTTL        = 5 * time.Second
	defaultServiceName     = "ggcache"
)

// EtcdConfig configures an Etcd Discovery instance.
type EtcdConfig struct {
	Endpoints   []string
	ServiceName string
	DialTimeout time.Duration
	LeaseTTL    time.Duration
}

// Etcd is a Discovery implementation backed by etcd v3 leases and prefix watch.
type Etcd struct {
	client      *clientv3.Client
	manager     endpoints.Manager
	serviceName string
	leaseTTL    int64
}

// NewEtcd connects to etcd and prepares an endpoint manager for cfg.ServiceName.
func NewEtcd(cfg EtcdConfig) (*Etcd, error) {
	if len(cfg.Endpoints) == 0 {
		return nil, errors.New("discovery: etcd endpoints must not be empty")
	}
	if cfg.ServiceName == "" {
		cfg.ServiceName = defaultServiceName
	}
	if cfg.DialTimeout <= 0 {
		cfg.DialTimeout = defaultEtcdDialTimeout
	}
	if cfg.LeaseTTL <= 0 {
		cfg.LeaseTTL = defaultLeaseTTL
	}
	ttlSec := max(int64(cfg.LeaseTTL.Seconds()), 1)

	cli, err := clientv3.New(clientv3.Config{
		Endpoints:   cfg.Endpoints,
		DialTimeout: cfg.DialTimeout,
	})
	if err != nil {
		return nil, fmt.Errorf("discovery: connect etcd: %w", err)
	}

	mgr, err := endpoints.NewManager(cli, cfg.ServiceName)
	if err != nil {
		_ = cli.Close()
		return nil, fmt.Errorf("discovery: create endpoint manager: %w", err)
	}

	return &Etcd{
		client:      cli,
		manager:     mgr,
		serviceName: cfg.ServiceName,
		leaseTTL:    ttlSec,
	}, nil
}

// Register creates an etcd lease, registers addr under the service prefix, and
// keeps the lease alive until ctx is canceled. On cancellation it revokes the
// lease so peers converge immediately instead of waiting for TTL expiration.
func (e *Etcd) Register(ctx context.Context, addr string) error {
	lease, err := e.client.Grant(ctx, e.leaseTTL)
	if err != nil {
		return fmt.Errorf("discovery: grant lease: %w", err)
	}

	key := e.serviceName + "/" + addr
	if err := e.manager.AddEndpoint(ctx, key, endpoints.Endpoint{Addr: addr}, clientv3.WithLease(lease.ID)); err != nil {
		return fmt.Errorf("discovery: add endpoint %s: %w", addr, err)
	}

	keepAliveCh, err := e.client.KeepAlive(ctx, lease.ID)
	if err != nil {
		return fmt.Errorf("discovery: start keepalive: %w", err)
	}

	defer func() {
		revokeCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, _ = e.client.Revoke(revokeCtx, lease.ID)
	}()

	for {
		select {
		case <-ctx.Done():
			return nil
		case _, ok := <-keepAliveCh:
			if !ok {
				return errors.New("discovery: etcd keepalive channel closed")
			}
		}
	}
}

// List returns all currently registered peer addresses sorted lexicographically.
func (e *Etcd) List(ctx context.Context) ([]string, error) {
	eps, err := e.manager.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("discovery: list endpoints: %w", err)
	}
	peers := make([]string, 0, len(eps))
	for _, ep := range eps {
		if ep.Addr != "" {
			peers = append(peers, ep.Addr)
		}
	}
	slices.Sort(peers)
	return peers, nil
}

// Watch streams updated peer lists whenever endpoints under the service prefix
// are added or removed.
func (e *Etcd) Watch(ctx context.Context) (<-chan []string, error) {
	out := make(chan []string, 1)
	watchCh := e.client.Watch(ctx, e.serviceName+"/", clientv3.WithPrefix())

	go func() {
		defer close(out)
		for resp := range watchCh {
			if resp.Err() != nil {
				return
			}
			if len(resp.Events) == 0 {
				continue
			}
			listCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			peers, err := e.List(listCtx)
			cancel()
			if err != nil {
				continue
			}
			select {
			case <-out:
			default:
			}
			select {
			case out <- peers:
			case <-ctx.Done():
				return
			}
		}
	}()

	return out, nil
}

// Close closes the underlying etcd client.
func (e *Etcd) Close() error {
	return e.client.Close()
}
