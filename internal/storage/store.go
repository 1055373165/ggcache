// Package storage implements a sharded, concurrency-safe in-memory KV store
// with per-entry TTL, monotonic LWW versioning, tombstones, and pluggable
// eviction policies or a zero-pointer ring-buffer arena backend.
package storage

import (
	"fmt"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/1055373165/ggcache/internal/eviction"
)

const (
	defaultShards          = 64
	defaultCleanupInterval = 30 * time.Second
	defaultTombstoneTTL    = 5 * time.Minute
	promoteBufSize         = 64
)

// Backend selects the underlying local storage engine.
type Backend string

// Supported storage backends.
const (
	BackendStandard Backend = "standard"
	BackendArena    Backend = "arena"
)

// ParseBackend converts a case-insensitive backend name into a Backend.
func ParseBackend(s string) (Backend, error) {
	switch b := Backend(strings.ToLower(s)); b {
	case "", BackendStandard:
		return BackendStandard, nil
	case BackendArena:
		return BackendArena, nil
	default:
		return "", fmt.Errorf("storage: unknown backend %q", s)
	}
}

// Options configures a Store.
type Options struct {
	Backend         Backend
	MaxBytes        int64
	Policy          eviction.Kind
	Shards          int
	CleanupInterval time.Duration
	TombstoneTTL    time.Duration
	// Now overrides time.Now for deterministic tests.
	Now func() time.Time
	// OnEvict is invoked whenever an entry is evicted due to memory pressure.
	OnEvict func(key string)
}

type shard struct {
	mu         sync.RWMutex
	policy     eviction.Policy
	promotes   [promoteBufSize]atomic.Pointer[eviction.Entry]
	promoteIdx atomic.Uint64
	draining   atomic.Bool
}

func (sh *shard) drainPromotesLocked(kind eviction.Kind) {
	var lastKey string
	for i := range sh.promotes {
		ep := sh.promotes[i].Swap(nil)
		if ep == nil {
			continue
		}
		if kind != eviction.LFU && ep.Key == lastKey {
			continue
		}
		lastKey = ep.Key
		sh.policy.Get(ep.Key)
	}
}

// Stats is a point-in-time snapshot of Store usage.
type Stats struct {
	Items int64
	Bytes int64
	ARC   *eviction.ARCStats
}

// Store is a sharded, thread-safe KV store.
type Store struct {
	backend      Backend
	shards       []shard
	arena        []arenaShard
	shardMask    uint64
	policyKind   eviction.Kind
	tombstoneTTL time.Duration
	now          func() time.Time

	lastVer atomic.Uint64
	stopCh  chan struct{}
	wg      sync.WaitGroup
	closed  atomic.Bool
}

// New creates a Store and starts its background expiration sweeper.
// Call Close to stop background goroutines.
func New(opts Options) (*Store, error) {
	if opts.MaxBytes <= 0 {
		return nil, fmt.Errorf("storage: MaxBytes must be positive, got %d", opts.MaxBytes)
	}
	backend, err := ParseBackend(string(opts.Backend))
	if err != nil {
		return nil, err
	}
	if opts.Policy == "" {
		opts.Policy = eviction.ARC
	}
	numShards := opts.Shards
	if numShards <= 0 {
		numShards = defaultShards
	}
	numShards = nextPowerOfTwo(numShards)

	cleanupInterval := opts.CleanupInterval
	if cleanupInterval <= 0 {
		cleanupInterval = defaultCleanupInterval
	}
	tombstoneTTL := opts.TombstoneTTL
	if tombstoneTTL <= 0 {
		tombstoneTTL = defaultTombstoneTTL
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	perShard := max(opts.MaxBytes/int64(numShards), 1024)
	s := &Store{
		backend:      backend,
		shardMask:    uint64(numShards - 1),
		policyKind:   opts.Policy,
		tombstoneTTL: tombstoneTTL,
		now:          nowFn,
		stopCh:       make(chan struct{}),
	}

	if backend == BackendArena {
		if perShard > math.MaxUint32 {
			perShard = math.MaxUint32
		}
		s.arena = make([]arenaShard, numShards)
		for i := range s.arena {
			initArenaShard(&s.arena[i], perShard, opts.OnEvict)
		}
	} else {
		var onEvict func(*eviction.Entry)
		if opts.OnEvict != nil {
			onEvict = func(e *eviction.Entry) { opts.OnEvict(e.Key) }
		}
		s.shards = make([]shard, numShards)
		for i := range s.shards {
			p, err := eviction.New(opts.Policy, perShard, onEvict)
			if err != nil {
				return nil, err
			}
			s.shards[i].policy = p
		}
	}

	s.wg.Add(1)
	go s.sweepLoop(cleanupInterval)
	return s, nil
}

// Close stops the background sweeper. It is safe to call more than once.
func (s *Store) Close() {
	if s.closed.CompareAndSwap(false, true) {
		close(s.stopCh)
		s.wg.Wait()
	}
}

// nextVersion generates a strictly increasing version derived from wall-clock
// nanoseconds so concurrent writes across nodes converge cleanly under LWW.
func (s *Store) nextVersion() uint64 {
	now := uint64(max(s.now().UnixNano(), 1))
	for {
		prev := s.lastVer.Load()
		next := now
		if next <= prev {
			next = prev + 1
		}
		if s.lastVer.CompareAndSwap(prev, next) {
			return next
		}
	}
}

// Get returns a copy of the value stored for key, or (nil, false) if missing,
// expired, or deleted.
func (s *Store) Get(key string) ([]byte, bool) {
	val, _, _, ok := s.getRaw(key)
	return val, ok
}

// GetEntry returns a defensive copy of the live entry for key (including Version
// and ExpireAt), or (nil, false) if missing, expired, or deleted.
func (s *Store) GetEntry(key string) (*eviction.Entry, bool) {
	val, ver, exp, ok := s.getRaw(key)
	if !ok {
		return nil, false
	}
	return &eviction.Entry{
		Key:      key,
		Value:    val,
		Version:  ver,
		ExpireAt: exp,
	}, true
}

func (s *Store) getRaw(key string) (val []byte, version uint64, expireAt int64, ok bool) {
	h := hashKey(key)
	now := s.now().UnixNano()
	idx := h & s.shardMask

	if s.backend == BackendArena {
		return s.arena[idx].get(h, key, now)
	}

	sh := &s.shards[idx]
	sh.mu.RLock()
	e, found := sh.policy.Peek(key)
	if !found {
		sh.mu.RUnlock()
		return nil, 0, 0, false
	}
	if e.Expired(now) {
		sh.mu.RUnlock()
		if sh.mu.TryLock() {
			if cur, exists := sh.policy.Peek(key); exists && cur.Expired(now) {
				sh.policy.Remove(key)
			}
			sh.mu.Unlock()
		}
		return nil, 0, 0, false
	}
	if e.Tombstone {
		sh.mu.RUnlock()
		return nil, 0, 0, false
	}
	val = cloneBytes(e.Value)
	version = e.Version
	expireAt = e.ExpireAt
	sh.mu.RUnlock()

	if s.policyKind != eviction.FIFO {
		pidx := sh.promoteIdx.Add(1)
		sh.promotes[pidx&(promoteBufSize-1)].Store(e)
		if pidx&(promoteBufSize-1) == promoteBufSize-1 && sh.draining.CompareAndSwap(false, true) {
			sh.mu.Lock()
			sh.drainPromotesLocked(s.policyKind)
			sh.mu.Unlock()
			sh.draining.Store(false)
		}
	}
	return val, version, expireAt, true
}

// BatchGet returns all found, non-expired values for keys.
func (s *Store) BatchGet(keys []string) map[string][]byte {
	res := make(map[string][]byte, len(keys))
	for _, k := range keys {
		if v, ok := s.Get(k); ok {
			res[k] = v
		}
	}
	return res
}

// Set stores key with value and optional ttl (zero means never expires) and
// returns the versioned Entry suitable for replication.
func (s *Store) Set(key string, value []byte, ttl time.Duration) *eviction.Entry {
	var expireAt int64
	if ttl > 0 {
		expireAt = s.now().Add(ttl).UnixNano()
	}
	e := &eviction.Entry{
		Key:      key,
		Value:    cloneBytes(value),
		Version:  s.nextVersion(),
		ExpireAt: expireAt,
	}
	s.Apply(e)
	return e
}

// Delete marks key as deleted with a tombstone and returns the tombstone Entry
// suitable for replication.
func (s *Store) Delete(key string) *eviction.Entry {
	e := &eviction.Entry{
		Key:       key,
		Version:   s.nextVersion(),
		ExpireAt:  s.now().Add(s.tombstoneTTL).UnixNano(),
		Tombstone: true,
	}
	s.Apply(e)
	return e
}

// Apply applies a versioned entry (write or tombstone) using last-write-wins.
// Returns true if the entry was newer than any existing entry and applied.
func (s *Store) Apply(e *eviction.Entry) bool {
	if e == nil || e.Key == "" {
		return false
	}
	now := s.now().UnixNano()
	if e.Expired(now) {
		return false
	}

	// Keep local clock ahead of observed versions.
	for {
		prev := s.lastVer.Load()
		if e.Version <= prev || s.lastVer.CompareAndSwap(prev, e.Version) {
			break
		}
	}

	h := hashKey(e.Key)
	idx := h & s.shardMask

	if s.backend == BackendArena {
		return s.arena[idx].apply(h, e)
	}

	sh := &s.shards[idx]
	sh.mu.Lock()
	defer sh.mu.Unlock()

	sh.drainPromotesLocked(s.policyKind)
	if existing, ok := sh.policy.Peek(e.Key); ok && existing.Version >= e.Version {
		return false
	}

	cp := &eviction.Entry{
		Key:       e.Key,
		Value:     cloneBytes(e.Value),
		Version:   e.Version,
		ExpireAt:  e.ExpireAt,
		Tombstone: e.Tombstone,
	}
	sh.policy.Add(cp)
	return true
}

// Stats aggregates item counts, byte usage, and optional ARC stats across shards.
func (s *Store) Stats() Stats {
	var out Stats
	if s.backend == BackendArena {
		for i := range s.arena {
			items, used := s.arena[i].stats()
			out.Items += items
			out.Bytes += used
		}
		return out
	}

	var arcAgg eviction.ARCStats
	hasARC := false
	for i := range s.shards {
		sh := &s.shards[i]
		sh.mu.RLock()
		out.Items += int64(sh.policy.Len())
		out.Bytes += sh.policy.Bytes()
		if insp, ok := sh.policy.(eviction.ARCInspector); ok {
			hasARC = true
			st := insp.ARCStats()
			arcAgg.T1Items += st.T1Items
			arcAgg.T2Items += st.T2Items
			arcAgg.B1Items += st.B1Items
			arcAgg.B2Items += st.B2Items
			arcAgg.TargetP += st.TargetP
		}
		sh.mu.RUnlock()
	}
	if hasARC {
		out.ARC = &arcAgg
	}
	return out
}

// SweepExpired removes all expired entries across all shards.
func (s *Store) SweepExpired() int {
	now := s.now().UnixNano()
	removed := 0
	if s.backend == BackendArena {
		for i := range s.arena {
			removed += s.arena[i].sweepExpired(now)
		}
		return removed
	}

	var expired []string
	for i := range s.shards {
		sh := &s.shards[i]
		expired = expired[:0]
		sh.mu.Lock()
		sh.policy.Range(func(e *eviction.Entry) bool {
			if e.Expired(now) {
				expired = append(expired, e.Key)
			}
			return true
		})
		for _, k := range expired {
			sh.policy.Remove(k)
			removed++
		}
		sh.mu.Unlock()
	}
	return removed
}

func (s *Store) sweepLoop(interval time.Duration) {
	defer s.wg.Done()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			s.SweepExpired()
		case <-s.stopCh:
			return
		}
	}
}

func cloneBytes(b []byte) []byte {
	if b == nil {
		return nil
	}
	c := make([]byte, len(b))
	copy(c, b)
	return c
}

func nextPowerOfTwo(n int) int {
	p := 1
	for p < n {
		p <<= 1
	}
	return p
}
