package eviction

import (
	"fmt"
	"testing"
)

func makeEntry(k, v string) *Entry {
	return &Entry{Key: k, Value: []byte(v)}
}

func TestAllPoliciesBasic(t *testing.T) {
	kinds := []Kind{LRU, LFU, FIFO, ARC}
	for _, kind := range kinds {
		t.Run(string(kind), func(t *testing.T) {
			var evicted []string
			p, err := New(kind, 1024, func(e *Entry) {
				evicted = append(evicted, e.Key)
			})
			if err != nil {
				t.Fatalf("New(%s): %v", kind, err)
			}

			e1 := makeEntry("k1", "v1")
			e2 := makeEntry("k2", "v2")
			p.Add(e1)
			p.Add(e2)

			if p.Len() != 2 {
				t.Fatalf("Len() = %d, want 2", p.Len())
			}
			if got, ok := p.Get("k1"); !ok || string(got.Value) != "v1" {
				t.Fatalf("Get(k1) = (%v, %v), want v1", got, ok)
			}
			// Update existing key.
			p.Add(makeEntry("k1", "v1-updated"))
			if got, ok := p.Peek("k1"); !ok || string(got.Value) != "v1-updated" {
				t.Fatalf("Peek(k1) after update = (%v, %v)", got, ok)
			}
			if p.Len() != 2 {
				t.Fatalf("Len() after update = %d, want 2", p.Len())
			}

			// Oversized entry is ignored and does not panic.
			huge := &Entry{Key: "huge", Value: make([]byte, 2048)}
			p.Add(huge)
			if _, ok := p.Peek("huge"); ok {
				t.Fatalf("oversized entry should not be stored")
			}

			// Remove does not trigger eviction callback.
			if _, ok := p.Remove("k2"); !ok {
				t.Fatalf("Remove(k2) = false, want true")
			}
			if p.Len() != 1 || len(evicted) != 0 {
				t.Fatalf("after Remove: len=%d evicted=%v", p.Len(), evicted)
			}
		})
	}
}

func TestLRUEvictionOrder(t *testing.T) {
	// Budget fits exactly 2 small entries (each ~100 bytes).
	unit := makeEntry("k1", "vv").Size()
	var evicted []string
	p, _ := New(LRU, unit*2, func(e *Entry) { evicted = append(evicted, e.Key) })

	p.Add(makeEntry("k1", "vv"))
	p.Add(makeEntry("k2", "vv"))
	p.Get("k1") // k1 becomes MRU, k2 becomes LRU
	p.Add(makeEntry("k3", "vv"))

	if len(evicted) != 1 || evicted[0] != "k2" {
		t.Fatalf("evicted = %v, want [k2]", evicted)
	}
}

func TestFIFOEvictionOrder(t *testing.T) {
	unit := makeEntry("k1", "vv").Size()
	var evicted []string
	p, _ := New(FIFO, unit*2, func(e *Entry) { evicted = append(evicted, e.Key) })

	p.Add(makeEntry("k1", "vv"))
	p.Add(makeEntry("k2", "vv"))
	p.Get("k1") // FIFO ignores access recency
	p.Add(makeEntry("k3", "vv"))

	if len(evicted) != 1 || evicted[0] != "k1" {
		t.Fatalf("evicted = %v, want [k1]", evicted)
	}
}

func TestLFUEvictionOrder(t *testing.T) {
	unit := makeEntry("k1", "vv").Size()
	var evicted []string
	p, _ := New(LFU, unit*2, func(e *Entry) { evicted = append(evicted, e.Key) })

	p.Add(makeEntry("k1", "vv"))
	p.Add(makeEntry("k2", "vv"))
	p.Get("k1")
	p.Get("k1") // k1 freq=3, k2 freq=1
	p.Add(makeEntry("k3", "vv"))

	if len(evicted) != 1 || evicted[0] != "k2" {
		t.Fatalf("evicted = %v, want [k2]", evicted)
	}
}

func TestARCAdaptation(t *testing.T) {
	unit := makeEntry("k01", "val").Size()
	p, _ := New(ARC, unit*3, nil)
	insp := p.(ARCInspector)

	// Fill T1 with 3 items.
	p.Add(makeEntry("k01", "val"))
	p.Add(makeEntry("k02", "val"))
	p.Add(makeEntry("k03", "val"))

	// Access k02 -> promoted to T2.
	if _, ok := p.Get("k02"); !ok {
		t.Fatal("expected k02 hit")
	}
	st := insp.ARCStats()
	if st.T1Items != 2 || st.T2Items != 1 {
		t.Fatalf("unexpected ARC split: %+v", st)
	}

	// Insert k04 -> evicts k01 from T1 to B1.
	p.Add(makeEntry("k04", "val"))
	if _, ok := p.Peek("k01"); ok {
		t.Fatal("expected k01 to be evicted")
	}
	if insp.ARCStats().B1Items == 0 {
		t.Fatal("expected ghost entry in B1")
	}

	// Re-inserting k01 hits B1 -> p should increase (favor recency) and k01 moves to T2.
	pBefore := insp.ARCStats().TargetP
	p.Add(makeEntry("k01", "val"))
	pAfter := insp.ARCStats().TargetP
	if pAfter <= pBefore {
		t.Fatalf("expected p to increase on B1 hit: before=%d after=%d", pBefore, pAfter)
	}
	if p.Bytes() > unit*3 {
		t.Fatalf("ARC exceeded budget: %d > %d", p.Bytes(), unit*3)
	}
}

func BenchmarkPolicies(b *testing.B) {
	keys := make([]string, 1024)
	for i := range keys {
		keys[i] = fmt.Sprintf("key-%04d", i)
	}
	val := []byte("benchmark-payload-value")

	for _, kind := range []Kind{LRU, LFU, FIFO, ARC} {
		b.Run(string(kind), func(b *testing.B) {
			p, _ := New(kind, 64*1024, nil)
			for i := range 512 {
				p.Add(&Entry{Key: keys[i], Value: val})
			}
			b.ResetTimer()
			for i := range b.N {
				k := keys[i%len(keys)]
				if _, ok := p.Get(k); !ok {
					p.Add(&Entry{Key: k, Value: val})
				}
			}
		})
	}
}
