package discovery

import (
	"context"
	"slices"
	"sync"
)

// Static is a Discovery implementation backed by an in-memory peer list.
// It is intended for local development, tests, and static cluster topologies.
type Static struct {
	mu       sync.RWMutex
	peers    []string
	watchers map[chan []string]struct{}
}

// NewStatic creates a Static discovery instance with the initial peer list.
func NewStatic(peers ...string) *Static {
	return &Static{
		peers:    dedupSorted(peers),
		watchers: make(map[chan []string]struct{}),
	}
}

// Register adds addr to the peer list (if not already present) and blocks until
// ctx is canceled.
func (s *Static) Register(ctx context.Context, addr string) error {
	if addr != "" {
		s.mu.Lock()
		if !slices.Contains(s.peers, addr) {
			s.peers = dedupSorted(append(s.peers, addr))
			s.broadcastLocked()
		}
		s.mu.Unlock()
	}
	<-ctx.Done()
	return nil
}

// SetPeers replaces the current peer list and notifies all active watchers.
func (s *Static) SetPeers(peers ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.peers = dedupSorted(peers)
	s.broadcastLocked()
}

// List returns a copy of the current peer list.
func (s *Static) List(_ context.Context) ([]string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.peers), nil
}

// Watch subscribes to peer list updates until ctx is canceled.
func (s *Static) Watch(ctx context.Context) (<-chan []string, error) {
	ch := make(chan []string, 1)
	s.mu.Lock()
	s.watchers[ch] = struct{}{}
	s.mu.Unlock()

	go func() {
		<-ctx.Done()
		s.mu.Lock()
		delete(s.watchers, ch)
		close(ch)
		s.mu.Unlock()
	}()
	return ch, nil
}

// Close implements Discovery.
func (s *Static) Close() error { return nil }

func (s *Static) broadcastLocked() {
	snap := slices.Clone(s.peers)
	for ch := range s.watchers {
		// Replace any unread snapshot so slow watchers see the latest view.
		select {
		case <-ch:
		default:
		}
		ch <- snap
	}
}

func dedupSorted(in []string) []string {
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, p := range in {
		if p == "" {
			continue
		}
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	slices.Sort(out)
	return out
}
