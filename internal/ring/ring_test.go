package ring

import (
	"fmt"
	"slices"
	"testing"
)

func TestRingBasicAndReplication(t *testing.T) {
	empty := New(64, nil)
	if empty.Get("k") != "" || empty.GetN("k", 2) != nil {
		t.Fatal("empty ring should return empty results")
	}

	nodes := []string{"127.0.0.1:9001", "127.0.0.1:9002", "127.0.0.1:9003"}
	r := New(128, append(nodes, "127.0.0.1:9001", "")) // duplicates & empty ignored
	if r.Len() != 3 {
		t.Fatalf("Len() = %d, want 3", r.Len())
	}

	owners := r.GetN("user:42", 2)
	if len(owners) != 2 || owners[0] == owners[1] {
		t.Fatalf("GetN(2) = %v, want 2 distinct nodes", owners)
	}
	if owners[0] != r.Get("user:42") {
		t.Fatalf("primary mismatch: GetN[0]=%s Get=%s", owners[0], r.Get("user:42"))
	}

	// Requesting more replicas than nodes caps at len(nodes).
	all := r.GetN("user:42", 10)
	if len(all) != 3 {
		t.Fatalf("GetN(10) = %v, want 3 nodes", all)
	}
}

func TestRingMinimalDisruption(t *testing.T) {
	r3 := New(128, []string{"n1", "n2", "n3"})
	r4 := New(128, []string{"n1", "n2", "n3", "n4"})

	const total = 10_000
	moved := 0
	for i := range total {
		k := fmt.Sprintf("key-%d", i)
		if r3.Get(k) != r4.Get(k) {
			moved++
		}
	}
	// Adding a 4th node should move roughly 25% of keys (allow generous 15%-35% band).
	ratio := float64(moved) / float64(total)
	if ratio < 0.15 || ratio > 0.35 {
		t.Fatalf("unexpected key movement ratio: %.3f (%d/%d)", ratio, moved, total)
	}
}

func TestRingIsOwner(t *testing.T) {
	nodes := []string{"n1", "n2", "n3", "n4", "n5"}
	r := New(128, nodes)

	for _, n := range []int{1, 2, 3, 4, 5, 8} {
		for i := range 1000 {
			k := fmt.Sprintf("key:%d", i)
			owners := r.GetN(k, n)
			for _, self := range nodes {
				gotOwner, gotPrimary := r.IsOwner(k, self, n)
				wantOwner := slices.Contains(owners, self)
				if gotOwner != wantOwner || gotPrimary != owners[0] {
					t.Fatalf("IsOwner(%q, %q, %d) = (%v, %q), want (%v, %q)",
						k, self, n, gotOwner, gotPrimary, wantOwner, owners[0])
				}
			}
		}
	}
}
