package eviction

// freqNode groups all entries with the same access count. Nodes form a list
// ordered by ascending frequency; entries inside a node are ordered by
// recency so ties are broken by evicting the least recently used.
type freqNode struct {
	count      uint64
	items      list
	prev, next *freqNode
}

// lfu evicts the least frequently used entry in O(1).
type lfu struct {
	maxBytes int64
	bytes    int64
	head     freqNode // sentinel; head.next has the lowest count
	items    map[string]*Entry
	onEvict  func(*Entry)
}

func newLFU(maxBytes int64, onEvict func(*Entry)) *lfu {
	p := &lfu{maxBytes: maxBytes, items: make(map[string]*Entry), onEvict: onEvict}
	p.head.next = &p.head
	p.head.prev = &p.head
	return p
}

func (p *lfu) Get(key string) (*Entry, bool) {
	e, ok := p.items[key]
	if ok {
		p.touch(e)
	}
	return e, ok
}

func (p *lfu) Peek(key string) (*Entry, bool) {
	e, ok := p.items[key]
	return e, ok
}

func (p *lfu) Add(e *Entry) {
	e.size = e.Size()
	old, exists := p.items[e.Key]
	if e.size > p.maxBytes {
		if exists {
			p.unlink(old)
		}
		return
	}
	if exists {
		// Inherit the access history of the replaced entry.
		node := old.freq
		node.items.replace(old, e)
		e.freq = node
		old.freq = nil
		p.bytes += e.size - old.size
		p.items[e.Key] = e
		p.touch(e)
	} else {
		node := p.head.next
		if node == &p.head || node.count != 1 {
			node = p.insertNodeAfter(&p.head, 1)
		}
		node.items.pushFront(e)
		e.freq = node
		p.bytes += e.size
		p.items[e.Key] = e
	}
	for p.bytes > p.maxBytes {
		victim := p.head.next.items.back()
		p.unlink(victim)
		p.onEvict(victim)
	}
}

func (p *lfu) Remove(key string) (*Entry, bool) {
	e, ok := p.items[key]
	if ok {
		p.unlink(e)
	}
	return e, ok
}

func (p *lfu) Len() int     { return len(p.items) }
func (p *lfu) Bytes() int64 { return p.bytes }

func (p *lfu) Range(fn func(*Entry) bool) {
	for n := p.head.next; n != &p.head; n = n.next {
		if !n.items.each(fn) {
			return
		}
	}
}

// touch moves e to the node for count+1.
func (p *lfu) touch(e *Entry) {
	cur := e.freq
	next := cur.next
	if next == &p.head || next.count != cur.count+1 {
		next = p.insertNodeAfter(cur, cur.count+1)
	}
	cur.items.remove(e)
	next.items.pushFront(e)
	e.freq = next
	if cur.items.len == 0 {
		p.removeNode(cur)
	}
}

func (p *lfu) unlink(e *Entry) {
	node := e.freq
	node.items.remove(e)
	e.freq = nil
	if node.items.len == 0 {
		p.removeNode(node)
	}
	p.bytes -= e.size
	delete(p.items, e.Key)
}

func (p *lfu) insertNodeAfter(at *freqNode, count uint64) *freqNode {
	n := &freqNode{count: count, prev: at, next: at.next}
	n.items.init()
	at.next.prev = n
	at.next = n
	return n
}

func (p *lfu) removeNode(n *freqNode) {
	n.prev.next = n.next
	n.next.prev = n.prev
	n.prev, n.next = nil, nil
}
