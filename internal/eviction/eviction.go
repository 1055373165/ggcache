// Package eviction implements bounded, byte-weighted cache replacement
// policies. Policies are not safe for concurrent use; callers serialize access.
package eviction

import (
	"fmt"
	"strings"
)

// entryOverhead approximates the per-entry bookkeeping cost (struct, map slot,
// list links) so that the byte budget tracks real memory more closely.
const entryOverhead = 96

// Entry is a cache item. Once added to a policy, Key and Value must not be
// modified.
type Entry struct {
	Key       string
	Value     []byte
	Version   uint64
	ExpireAt  int64 // Unix nanoseconds; zero means never.
	Tombstone bool

	size       int64
	prev, next *Entry
	freq       *freqNode // LFU
	inT2       bool      // ARC: entry lives in T2, or ghost lives in B2
}

// Size returns the number of bytes the entry is charged against the budget.
func (e *Entry) Size() int64 {
	return int64(len(e.Key)+len(e.Value)) + entryOverhead
}

// Expired reports whether the entry has expired at now (Unix nanoseconds).
func (e *Entry) Expired(now int64) bool {
	return e.ExpireAt != 0 && now >= e.ExpireAt
}

// Policy is a bounded set of entries with a replacement strategy.
type Policy interface {
	// Get returns the entry for key and records an access.
	Get(key string) (*Entry, bool)
	// Peek returns the entry for key without recording an access.
	Peek(key string) (*Entry, bool)
	// Add inserts e, replacing any entry with the same key, and evicts
	// entries until the policy fits its budget. Entries larger than the
	// whole budget are not stored.
	Add(e *Entry)
	// Remove deletes the entry for key without invoking the eviction callback.
	Remove(key string) (*Entry, bool)
	// Len returns the number of entries.
	Len() int
	// Bytes returns the bytes currently charged.
	Bytes() int64
	// Range calls fn for every entry until fn returns false. fn must not
	// modify the policy.
	Range(fn func(*Entry) bool)
}

// Kind names a replacement policy.
type Kind string

// Supported policies.
const (
	LRU  Kind = "lru"
	LFU  Kind = "lfu"
	FIFO Kind = "fifo"
	ARC  Kind = "arc"
)

// ParseKind converts a case-insensitive policy name into a Kind.
func ParseKind(s string) (Kind, error) {
	switch k := Kind(strings.ToLower(s)); k {
	case LRU, LFU, FIFO, ARC:
		return k, nil
	default:
		return "", fmt.Errorf("eviction: unknown policy %q", s)
	}
}

// New returns a policy of the given kind holding at most maxBytes. onEvict,
// if non-nil, is called for every entry evicted to make room.
func New(kind Kind, maxBytes int64, onEvict func(*Entry)) (Policy, error) {
	if maxBytes <= 0 {
		return nil, fmt.Errorf("eviction: maxBytes must be positive, got %d", maxBytes)
	}
	if onEvict == nil {
		onEvict = func(*Entry) {}
	}
	switch kind {
	case LRU:
		return newLRU(maxBytes, onEvict), nil
	case LFU:
		return newLFU(maxBytes, onEvict), nil
	case FIFO:
		return newFIFO(maxBytes, onEvict), nil
	case ARC:
		return newARC(maxBytes, onEvict), nil
	default:
		return nil, fmt.Errorf("eviction: unknown policy %q", kind)
	}
}
