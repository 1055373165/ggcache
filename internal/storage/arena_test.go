package storage

import (
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/1055373165/ggcache/internal/eviction"
)

func TestStoreArenaCRUDTTLWrapAndLWW(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	var mu sync.Mutex
	clock := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	var evictedMu sync.Mutex
	evicted := make(map[string]int)

	// 1 shard of 2 KiB forces multiple ring wrap-arounds.
	s, err := New(Options{
		Backend:         BackendArena,
		MaxBytes:        2048,
		Shards:          1,
		CleanupInterval: time.Hour,
		Now:             clock,
		OnEvict: func(key string) {
			evictedMu.Lock()
			evicted[key]++
			evictedMu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("New arena: %v", err)
	}
	defer s.Close()

	// Oversized entry is safely ignored.
	s.Set("huge", make([]byte, 4096), 0)
	if _, ok := s.Get("huge"); ok {
		t.Fatal("oversized entry should not be stored")
	}

	// TTL check.
	s.Set("ttl-key", []byte("ephemeral"), 5*time.Second)
	if v, ok := s.Get("ttl-key"); !ok || string(v) != "ephemeral" {
		t.Fatalf("Get(ttl-key) = (%q, %v)", v, ok)
	}
	advance(6 * time.Second)
	if _, ok := s.Get("ttl-key"); ok {
		t.Fatal("expected ttl-key to expire")
	}

	// LWW + tombstone check.
	s.Set("victim", []byte("alive"), 0)
	stale := &eviction.Entry{Key: "victim", Value: []byte("zombie"), Version: 1}
	s.Delete("victim")
	if _, ok := s.Get("victim"); ok {
		t.Fatal("expected victim to be deleted")
	}
	if s.Apply(stale) {
		t.Fatal("stale Apply should be rejected by tombstone")
	}

	// Write enough entries to wrap around the 2 KiB ring several times.
	val := make([]byte, 200)
	for i := range 30 {
		s.Set(fmt.Sprintf("ring-%02d", i), val, 0)
	}

	// Recent entries must be readable; oldest entries must have been evicted.
	if _, ok := s.Get("ring-00"); ok {
		t.Fatal("expected ring-00 to be evicted after ring wrap-around")
	}
	if got, ok := s.Get("ring-29"); !ok || len(got) != 200 {
		t.Fatalf("Get(ring-29) = (len=%d, %v), want len=200", len(got), ok)
	}

	evictedMu.Lock()
	evCount := len(evicted)
	evictedMu.Unlock()
	if evCount == 0 {
		t.Fatal("expected OnEvict callbacks during ring wrap-around")
	}
}

func TestStoreArenaConcurrentRace(t *testing.T) {
	s, err := New(Options{
		Backend:         BackendArena,
		MaxBytes:        128 << 10,
		Shards:          16,
		CleanupInterval: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New arena: %v", err)
	}
	defer s.Close()

	var wg sync.WaitGroup
	for g := range 16 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 1000 {
				k := fmt.Sprintf("k-%d", (id*17+i)%150)
				switch i % 4 {
				case 0:
					s.Set(k, []byte("arena-concurrent-payload"), 40*time.Millisecond)
				case 1, 2:
					s.Get(k)
				case 3:
					s.Delete(k)
				}
			}
		}(g)
	}
	wg.Wait()
	_ = s.Stats()
}

func TestStoreArenaHeapObjectsComparison(t *testing.T) {
	const entries = 50_000
	val := make([]byte, 128)

	measure := func(backend Backend) (heapObjects uint64, st Stats) {
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)

		s, err := New(Options{
			Backend:  backend,
			MaxBytes: 32 << 20,
			Policy:   eviction.ARC,
			Shards:   64,
		})
		if err != nil {
			t.Fatalf("New(%s): %v", backend, err)
		}
		for i := range entries {
			s.Set(fmt.Sprintf("gc-key-%06d", i), val, 0)
		}
		runtime.GC()
		runtime.ReadMemStats(&after)
		st = s.Stats()
		heapObjects = after.HeapObjects
		s.Close()
		return heapObjects, st
	}

	stdObjs, stdStats := measure(BackendStandard)
	arenaObjs, arenaStats := measure(BackendArena)

	t.Logf("Standard (50k entries): items=%d HeapObjects=%d", stdStats.Items, stdObjs)
	t.Logf("Arena    (50k entries): items=%d HeapObjects=%d", arenaStats.Items, arenaObjs)

	if arenaObjs >= stdObjs {
		t.Fatalf("expected Arena HeapObjects (%d) < Standard HeapObjects (%d)", arenaObjs, stdObjs)
	}
}

func BenchmarkStoreArenaGetParallel(b *testing.B) {
	s, _ := New(Options{Backend: BackendArena, MaxBytes: 64 << 20, Shards: 64})
	defer s.Close()

	keys := make([]string, 4096)
	for i := range keys {
		keys[i] = fmt.Sprintf("key-%05d", i)
		s.Set(keys[i], []byte("value-payload-0123456789"), 0)
	}

	var idx atomic.Uint64
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			i := idx.Add(1)
			s.Get(keys[i%uint64(len(keys))])
		}
	})
}

func BenchmarkStoreArenaHotKeyParallel(b *testing.B) {
	s, _ := New(Options{Backend: BackendArena, MaxBytes: 64 << 20, Shards: 64})
	defer s.Close()

	s.Set("hot-key", []byte("value-payload-0123456789"), 0)

	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			s.Get("hot-key")
		}
	})
}
