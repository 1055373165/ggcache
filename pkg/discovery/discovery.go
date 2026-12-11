// Package discovery abstracts cluster membership registration and watching.
package discovery

import "context"

// Discovery provides service registration and peer membership discovery.
type Discovery interface {
	// Register announces addr as an active member until ctx is canceled or an
	// unrecoverable error occurs (such as losing an etcd lease).
	Register(ctx context.Context, addr string) error

	// List returns the current list of active peer addresses.
	List(ctx context.Context) ([]string, error)

	// Watch returns a channel that emits the full peer list whenever
	// membership changes. The channel is closed when ctx is canceled.
	Watch(ctx context.Context) (<-chan []string, error)

	// Close releases underlying resources.
	Close() error
}
