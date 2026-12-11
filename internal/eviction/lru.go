package eviction

// lru evicts the least recently used entry.
type lru struct {
	maxBytes int64
	ll       list // front is most recently used
	items    map[string]*Entry
	onEvict  func(*Entry)
}

func newLRU(maxBytes int64, onEvict func(*Entry)) *lru {
	p := &lru{maxBytes: maxBytes, items: make(map[string]*Entry), onEvict: onEvict}
	p.ll.init()
	return p
}

func (p *lru) Get(key string) (*Entry, bool) {
	e, ok := p.items[key]
	if ok {
		p.ll.moveToFront(e)
	}
	return e, ok
}

func (p *lru) Peek(key string) (*Entry, bool) {
	e, ok := p.items[key]
	return e, ok
}

func (p *lru) Add(e *Entry) {
	e.size = e.Size()
	if old, ok := p.items[e.Key]; ok {
		p.ll.remove(old)
		delete(p.items, e.Key)
	}
	if e.size > p.maxBytes {
		return
	}
	p.ll.pushFront(e)
	p.items[e.Key] = e
	for p.ll.bytes > p.maxBytes {
		victim := p.ll.back()
		p.ll.remove(victim)
		delete(p.items, victim.Key)
		p.onEvict(victim)
	}
}

func (p *lru) Remove(key string) (*Entry, bool) {
	e, ok := p.items[key]
	if ok {
		p.ll.remove(e)
		delete(p.items, key)
	}
	return e, ok
}

func (p *lru) Len() int     { return p.ll.len }
func (p *lru) Bytes() int64 { return p.ll.bytes }

func (p *lru) Range(fn func(*Entry) bool) { p.ll.each(fn) }
