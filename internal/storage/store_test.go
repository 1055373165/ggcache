package storage

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/1055373165/ggcache/internal/eviction"
)

func TestStoreCRUDAndTTL(t *testing.T) {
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

	s, err := New(Options{
		MaxBytes:        1 << 20,
		Policy:          eviction.ARC,
		Shards:          8,
		CleanupInterval: time.Hour,
		Now:             clock,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer s.Close()

	s.Set("k1", []byte("v1"), 10*time.Second)
	s.Set("k2", []byte("v2"), 0)

	if v, ok := s.Get("k1"); !ok || string(v) != "v1" {
		t.Fatalf("Get(k1) = (%q, %v)", v, ok)
	}

	got := s.BatchGet([]string{"k1", "k2", "missing"})
	if len(got) != 2 || string(got["k1"]) != "v1" || string(got["k2"]) != "v2" {
		t.Fatalf("BatchGet = %v", got)
	}

	// Advance past k1's TTL; k2 (no TTL) must remain.
	advance(11 * time.Second)
	if _, ok := s.Get("k1"); ok {
		t.Fatal("expected k1 to expire")
	}
	if v, ok := s.Get("k2"); !ok || string(v) != "v2" {
		t.Fatalf("k2 should not expire: (%q, %v)", v, ok)
	}

	// Delete writes a tombstone; stale Apply must not resurrect it.
	oldEntry := &eviction.Entry{Key: "k2", Value: []byte("stale"), Version: 1}
	s.Delete("k2")
	if _, ok := s.Get("k2"); ok {
		t.Fatal("expected k2 to be deleted")
	}
	if applied := s.Apply(oldEntry); applied {
		t.Fatal("stale Apply should be rejected by tombstone")
	}
	if _, ok := s.Get("k2"); ok {
		t.Fatal("stale Apply resurrected deleted key")
	}

	// Sweep removes expired entries.
	s.Set("temp", []byte("x"), 5*time.Second)
	advance(6 * time.Second)
	if removed := s.SweepExpired(); removed < 1 {
		t.Fatalf("SweepExpired() = %d, want >= 1", removed)
	}
}

func TestStoreConcurrentAllPolicies(t *testing.T) {
	for _, kind := range []eviction.Kind{eviction.LRU, eviction.LFU, eviction.FIFO, eviction.ARC} {
		t.Run(string(kind), func(t *testing.T) {
			s, err := New(Options{
				MaxBytes:        256 << 10,
				Policy:          kind,
				Shards:          16,
				CleanupInterval: 20 * time.Millisecond,
			})
			if err != nil {
				t.Fatalf("New(%s): %v", kind, err)
			}
			defer s.Close()

			var wg sync.WaitGroup
			for g := range 12 {
				wg.Add(1)
				go func(id int) {
					defer wg.Done()
					for i := range 500 {
						k := fmt.Sprintf("key-%d", (id*31+i)%200)
						switch i % 4 {
						case 0:
							s.Set(k, []byte("payload-data"), 50*time.Millisecond)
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
		})
	}
}

func TestStoreHotKeyConcurrentRace(t *testing.T) {
	s, err := New(Options{
		MaxBytes:        1 << 20,
		Policy:          eviction.ARC,
		Shards:          16,
		CleanupInterval: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer s.Close()

	s.Set("hot-key", []byte("hot-value-payload"), 0)

	var wg sync.WaitGroup
	for range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 2000 {
				if i%200 == 0 {
					s.Set("hot-key", []byte("hot-value-payload-updated"), 50*time.Millisecond)
				} else {
					s.Get("hot-key")
				}
			}
		}()
	}
	wg.Wait()
}

func BenchmarkStoreGetParallel(b *testing.B) {
	s, _ := New(Options{MaxBytes: 64 << 20, Policy: eviction.LRU, Shards: 64})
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

func BenchmarkStoreHotKeyParallel(b *testing.B) {
	s, _ := New(Options{MaxBytes: 64 << 20, Policy: eviction.ARC, Shards: 64})
	defer s.Close()

	s.Set("hot-key", []byte("value-payload-0123456789"), 0)

	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			s.Get("hot-key")
		}
	})
}
