// Package ring implements an immutable, lock-free consistent hash ring that
// maps keys to one or more distinct physical nodes for replication.
package ring

import (
	"slices"
	"sort"
	"strconv"

	"github.com/cespare/xxhash/v2"
)

// DefaultReplicas is the default number of virtual nodes per physical node.
const DefaultReplicas = 128

type vnode struct {
	hash uint64
	node string
}

// Ring is an immutable consistent hash ring. All methods are safe for
// concurrent use without locking.
type Ring struct {
	replicas int
	vnodes   []vnode
	nodes    []string
}

// New builds a Ring for the given physical nodes. Duplicate or empty node
// addresses are ignored.
func New(replicas int, nodes []string) *Ring {
	if replicas <= 0 {
		replicas = DefaultReplicas
	}

	unique := make([]string, 0, len(nodes))
	seen := make(map[string]struct{}, len(nodes))
	for _, n := range nodes {
		if n == "" {
			continue
		}
		if _, dup := seen[n]; dup {
			continue
		}
		seen[n] = struct{}{}
		unique = append(unique, n)
	}
	slices.Sort(unique)

	vnodes := make([]vnode, 0, len(unique)*replicas)
	for _, n := range unique {
		for i := range replicas {
			h := xxhash.Sum64String(n + "#" + strconv.Itoa(i))
			vnodes = append(vnodes, vnode{hash: h, node: n})
		}
	}
	slices.SortFunc(vnodes, func(a, b vnode) int {
		if a.hash < b.hash {
			return -1
		}
		if a.hash > b.hash {
			return 1
		}
		if a.node < b.node {
			return -1
		}
		if a.node > b.node {
			return 1
		}
		return 0
	})

	return &Ring{
		replicas: replicas,
		vnodes:   vnodes,
		nodes:    unique,
	}
}

// Nodes returns a sorted copy of the physical nodes in the ring.
func (r *Ring) Nodes() []string {
	if r == nil || len(r.nodes) == 0 {
		return nil
	}
	return slices.Clone(r.nodes)
}

// Len returns the number of physical nodes in the ring.
func (r *Ring) Len() int {
	if r == nil {
		return 0
	}
	return len(r.nodes)
}

// Get returns the primary node responsible for key, or "" if the ring is empty.
func (r *Ring) Get(key string) string {
	if r == nil || len(r.vnodes) == 0 || key == "" {
		return ""
	}
	h := xxhash.Sum64String(key)
	idx := sort.Search(len(r.vnodes), func(i int) bool {
		return r.vnodes[i].hash >= h
	})
	if idx == len(r.vnodes) {
		idx = 0
	}
	return r.vnodes[idx].node
}

// GetN returns up to n distinct physical nodes responsible for key, starting
// with the primary owner followed by clockwise replicas.
func (r *Ring) GetN(key string, n int) []string {
	if r == nil || len(r.vnodes) == 0 || key == "" || n <= 0 {
		return nil
	}
	if n > len(r.nodes) {
		n = len(r.nodes)
	}

	h := xxhash.Sum64String(key)
	idx := sort.Search(len(r.vnodes), func(i int) bool {
		return r.vnodes[i].hash >= h
	})
	if idx == len(r.vnodes) {
		idx = 0
	}

	result := make([]string, 0, n)
	for offset := 0; offset < len(r.vnodes) && len(result) < n; offset++ {
		cand := r.vnodes[(idx+offset)%len(r.vnodes)].node
		if !slices.Contains(result, cand) {
			result = append(result, cand)
		}
	}
	return result
}

// IsOwner reports without heap allocation (for n <= 4) whether self is among
// the n distinct owners of key, and returns the primary owner.
func (r *Ring) IsOwner(key, self string, n int) (isOwner bool, primary string) {
	if r == nil || len(r.vnodes) == 0 || key == "" || n <= 0 {
		return false, ""
	}
	if n > len(r.nodes) {
		n = len(r.nodes)
	}
	if n > 4 {
		owners := r.GetN(key, n)
		if len(owners) == 0 {
			return false, ""
		}
		return slices.Contains(owners, self), owners[0]
	}

	h := xxhash.Sum64String(key)
	idx := sort.Search(len(r.vnodes), func(i int) bool {
		return r.vnodes[i].hash >= h
	})
	if idx == len(r.vnodes) {
		idx = 0
	}

	var seen [4]string
	count := 0
	for offset := 0; offset < len(r.vnodes) && count < n; offset++ {
		cand := r.vnodes[(idx+offset)%len(r.vnodes)].node
		dup := false
		for i := range count {
			if seen[i] == cand {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		seen[count] = cand
		count++
		if count == 1 {
			primary = cand
		}
		if cand == self {
			isOwner = true
		}
	}
	return isOwner, primary
}
