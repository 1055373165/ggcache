package eviction

// fifo evicts the oldest inserted entry. Accesses and updates do not change
// an entry's position.
type fifo struct {
	maxBytes int64
	ll       list // front is oldest
	items    map[string]*Entry
	onEvict  func(*Entry)
}

func newFIFO(maxBytes int64, onEvict func(*Entry)) *fifo {
	p := &fifo{maxBytes: maxBytes, items: make(map[string]*Entry), onEvict: onEvict}
	p.ll.init()
	return p
}

func (p *fifo) Get(key string) (*Entry, bool) { return p.Peek(key) }

func (p *fifo) Peek(key string) (*Entry, bool) {
	e, ok := p.items[key]
	return e, ok
}

func (p *fifo) Add(e *Entry) {
	e.size = e.Size()
	old, exists := p.items[e.Key]
	switch {
	case e.size > p.maxBytes:
		if exists {
			p.ll.remove(old)
			delete(p.items, e.Key)
		}
		return
	case exists:
		p.ll.replace(old, e)
	default:
		p.ll.pushBack(e)
	}
	p.items[e.Key] = e
	for p.ll.bytes > p.maxBytes {
		victim := p.ll.front()
		p.ll.remove(victim)
		delete(p.items, victim.Key)
		p.onEvict(victim)
	}
}

func (p *fifo) Remove(key string) (*Entry, bool) {
	e, ok := p.items[key]
	if ok {
		p.ll.remove(e)
		delete(p.items, key)
	}
	return e, ok
}

func (p *fifo) Len() int     { return p.ll.len }
func (p *fifo) Bytes() int64 { return p.ll.bytes }

func (p *fifo) Range(fn func(*Entry) bool) { p.ll.each(fn) }
