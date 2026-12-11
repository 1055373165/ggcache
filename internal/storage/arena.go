package storage

import (
	"encoding/binary"
	"sync"

	"github.com/cespare/xxhash/v2"

	"github.com/1055373165/ggcache/internal/eviction"
)

const (
	// Fixed 37-byte record header:
	//   [0:4]   recLen   uint32
	//   [4:8]   keyLen   uint32
	//   [8:12]  valLen   uint32
	//   [12:20] hash     uint64
	//   [20:28] version  uint64
	//   [28:36] expireAt int64
	//   [36]    flags    uint8 (bit 0 = tombstone)
	arenaHeaderSize    = 37
	arenaFlagTombstone = 1 << 0
)

// arenaShard is a zero-pointer ring-buffer shard. Both buf ([]byte) and
// index (map[uint64]uint32) contain no Go pointers, so the garbage collector
// marks them noscan and skips scanning cached entries entirely.
type arenaShard struct {
	mu      sync.RWMutex
	index   map[uint64]uint32
	buf     []byte
	head    uint32
	tail    uint32
	used    uint32
	end     uint32
	cap     uint32
	onEvict func(key string)
}

func initArenaShard(sh *arenaShard, capacity int64, onEvict func(string)) {
	cap32 := uint32(max(capacity, 1024))
	sh.index = make(map[uint64]uint32)
	sh.buf = make([]byte, cap32)
	sh.end = cap32
	sh.cap = cap32
	sh.onEvict = onEvict
}

func (sh *arenaShard) get(h uint64, key string, now int64) (val []byte, version uint64, expireAt int64, found bool) {
	sh.mu.RLock()
	off, ok := sh.index[h]
	if !ok {
		sh.mu.RUnlock()
		return nil, 0, 0, false
	}

	hdr := sh.buf[off : off+arenaHeaderSize]
	keyLen := binary.LittleEndian.Uint32(hdr[4:8])
	valLen := binary.LittleEndian.Uint32(hdr[8:12])
	version = binary.LittleEndian.Uint64(hdr[20:28])
	expireAt = int64(binary.LittleEndian.Uint64(hdr[28:36]))
	flags := hdr[36]

	keyStart := off + arenaHeaderSize
	keyEnd := keyStart + keyLen
	if string(sh.buf[keyStart:keyEnd]) != key {
		sh.mu.RUnlock()
		return nil, 0, 0, false
	}
	if expireAt != 0 && now >= expireAt {
		sh.mu.RUnlock()
		if sh.mu.TryLock() {
			if curOff, exists := sh.index[h]; exists && curOff == off {
				delete(sh.index, h)
			}
			sh.mu.Unlock()
		}
		return nil, 0, 0, false
	}
	if flags&arenaFlagTombstone != 0 {
		sh.mu.RUnlock()
		return nil, 0, 0, false
	}

	val = cloneBytes(sh.buf[keyEnd : keyEnd+valLen])
	sh.mu.RUnlock()
	return val, version, expireAt, true
}

func (sh *arenaShard) apply(h uint64, e *eviction.Entry) bool {
	recLen64 := int64(arenaHeaderSize) + int64(len(e.Key)) + int64(len(e.Value))
	if recLen64 > int64(sh.cap) {
		return false
	}
	recLen := uint32(recLen64)

	sh.mu.Lock()
	defer sh.mu.Unlock()

	if off, ok := sh.index[h]; ok {
		hdr := sh.buf[off : off+arenaHeaderSize]
		oldKeyLen := binary.LittleEndian.Uint32(hdr[4:8])
		oldVer := binary.LittleEndian.Uint64(hdr[20:28])
		keyStart := off + arenaHeaderSize
		if string(sh.buf[keyStart:keyStart+oldKeyLen]) == e.Key && oldVer >= e.Version {
			return false
		}
	}

	// Wrap tail back to 0 if the new record does not fit at the end of buf.
	if sh.tail+recLen > sh.cap {
		for sh.used > 0 && sh.head >= sh.tail {
			sh.evictHeadLocked()
		}
		if sh.used > 0 {
			sh.end = sh.tail
			sh.tail = 0
		}
	}

	// Evict oldest records until [tail, tail+recLen) is free.
	for sh.used > 0 && ((sh.tail <= sh.head && sh.tail+recLen > sh.head) || sh.used+recLen > sh.cap) {
		sh.evictHeadLocked()
	}

	off := sh.tail
	hdr := sh.buf[off : off+arenaHeaderSize]
	binary.LittleEndian.PutUint32(hdr[0:4], recLen)
	binary.LittleEndian.PutUint32(hdr[4:8], uint32(len(e.Key)))
	binary.LittleEndian.PutUint32(hdr[8:12], uint32(len(e.Value)))
	binary.LittleEndian.PutUint64(hdr[12:20], h)
	binary.LittleEndian.PutUint64(hdr[20:28], e.Version)
	binary.LittleEndian.PutUint64(hdr[28:36], uint64(e.ExpireAt))
	var flags uint8
	if e.Tombstone {
		flags |= arenaFlagTombstone
	}
	hdr[36] = flags

	keyStart := off + arenaHeaderSize
	copy(sh.buf[keyStart:], e.Key)
	copy(sh.buf[keyStart+uint32(len(e.Key)):], e.Value)

	sh.index[h] = off
	sh.tail += recLen
	sh.used += recLen
	return true
}

func (sh *arenaShard) evictHeadLocked() {
	hdr := sh.buf[sh.head : sh.head+arenaHeaderSize]
	recLen := binary.LittleEndian.Uint32(hdr[0:4])
	keyLen := binary.LittleEndian.Uint32(hdr[4:8])
	oldHash := binary.LittleEndian.Uint64(hdr[12:20])
	flags := hdr[36]

	if curOff, ok := sh.index[oldHash]; ok && curOff == sh.head {
		delete(sh.index, oldHash)
		if sh.onEvict != nil && flags&arenaFlagTombstone == 0 {
			keyStart := sh.head + arenaHeaderSize
			sh.onEvict(string(sh.buf[keyStart : keyStart+keyLen]))
		}
	}

	sh.head += recLen
	sh.used -= recLen
	switch {
	case sh.used == 0:
		sh.head = 0
		sh.tail = 0
		sh.end = sh.cap
	case sh.head >= sh.end:
		sh.head = 0
		sh.end = sh.cap
	}
}

func (sh *arenaShard) sweepExpired(now int64) int {
	removed := 0
	sh.mu.Lock()
	for h, off := range sh.index {
		expireAt := int64(binary.LittleEndian.Uint64(sh.buf[off+28 : off+36]))
		if expireAt != 0 && now >= expireAt {
			delete(sh.index, h)
			removed++
		}
	}
	sh.mu.Unlock()
	return removed
}

func (sh *arenaShard) stats() (items int64, used int64) {
	sh.mu.RLock()
	items = int64(len(sh.index))
	used = int64(sh.used)
	sh.mu.RUnlock()
	return items, used
}

func hashKey(key string) uint64 {
	return xxhash.Sum64String(key)
}
