package eviction

// ARCStats reports internal list sizes of an ARC policy.
type ARCStats struct {
	T1Items int
	T2Items int
	B1Items int
	B2Items int
	TargetP int64
}

// ARCInspector is optionally implemented by policies that expose ARC stats.
type ARCInspector interface {
	ARCStats() ARCStats
}

// arc implements a byte-weighted Adaptive Replacement Cache (Megiddo & Modha).
// T1 holds entries seen once recently; T2 holds entries seen at least twice.
// B1 and B2 hold lightweight ghost entries (key + size only) evicted from T1
// and T2 respectively, used to adapt the target byte budget p for T1.
type arc struct {
	maxBytes int64
	p        int64

	t1, t2 list
	b1, b2 list

	items  map[string]*Entry
	ghosts map[string]*Entry

	onEvict func(*Entry)
}

func newARC(maxBytes int64, onEvict func(*Entry)) *arc {
	a := &arc{
		maxBytes: maxBytes,
		items:    make(map[string]*Entry),
		ghosts:   make(map[string]*Entry),
		onEvict:  onEvict,
	}
	a.t1.init()
	a.t2.init()
	a.b1.init()
	a.b2.init()
	return a
}

func (a *arc) Get(key string) (*Entry, bool) {
	e, ok := a.items[key]
	if !ok {
		return nil, false
	}
	if !e.inT2 {
		a.t1.remove(e)
		e.inT2 = true
		a.t2.pushFront(e)
	} else {
		a.t2.moveToFront(e)
	}
	return e, true
}

func (a *arc) Peek(key string) (*Entry, bool) {
	e, ok := a.items[key]
	return e, ok
}

func (a *arc) Add(e *Entry) {
	e.size = e.Size()

	// Case 1: key already in T1 or T2 -> update in place and promote to T2.
	if old, ok := a.items[e.Key]; ok {
		a.removeLive(old)
		if e.size > a.maxBytes {
			return
		}
		e.inT2 = true
		a.t2.pushFront(e)
		a.items[e.Key] = e
		a.evictUntilFit(false)
		return
	}

	if e.size > a.maxBytes {
		return
	}

	// Case 2 & 3: key in ghost list B1 or B2 -> adapt p and insert into T2.
	if g, ok := a.ghosts[e.Key]; ok {
		inB2 := g.inT2
		if !inB2 {
			// Hit in B1: favor recency (increase p).
			delta := e.size
			if a.b1.bytes > 0 && a.b2.bytes > a.b1.bytes {
				delta = e.size * a.b2.bytes / a.b1.bytes
			}
			a.p = min(a.maxBytes, a.p+delta)
			a.b1.remove(g)
		} else {
			// Hit in B2: favor frequency (decrease p).
			delta := e.size
			if a.b2.bytes > 0 && a.b1.bytes > a.b2.bytes {
				delta = e.size * a.b1.bytes / a.b2.bytes
			}
			a.p = max(0, a.p-delta)
			a.b2.remove(g)
		}
		delete(a.ghosts, e.Key)

		a.evictForSize(e.size, inB2)
		e.inT2 = true
		a.t2.pushFront(e)
		a.items[e.Key] = e
		a.trimGhosts()
		return
	}

	// Case 4: completely new key -> insert into T1.
	a.evictForSize(e.size, false)
	e.inT2 = false
	a.t1.pushFront(e)
	a.items[e.Key] = e
	a.trimGhosts()
}

func (a *arc) Remove(key string) (*Entry, bool) {
	e, ok := a.items[key]
	if ok {
		a.removeLive(e)
	}
	return e, ok
}

func (a *arc) Len() int     { return len(a.items) }
func (a *arc) Bytes() int64 { return a.t1.bytes + a.t2.bytes }

func (a *arc) Range(fn func(*Entry) bool) {
	if !a.t1.each(fn) {
		return
	}
	a.t2.each(fn)
}

func (a *arc) ARCStats() ARCStats {
	return ARCStats{
		T1Items: a.t1.len,
		T2Items: a.t2.len,
		B1Items: a.b1.len,
		B2Items: a.b2.len,
		TargetP: a.p,
	}
}

func (a *arc) removeLive(e *Entry) {
	if e.inT2 {
		a.t2.remove(e)
	} else {
		a.t1.remove(e)
	}
	delete(a.items, e.Key)
}

func (a *arc) evictUntilFit(inB2 bool) {
	for a.Bytes() > a.maxBytes && a.Len() > 0 {
		a.evictOne(inB2)
	}
}

func (a *arc) evictForSize(needed int64, inB2 bool) {
	for a.Bytes()+needed > a.maxBytes && a.Len() > 0 {
		a.evictOne(inB2)
	}
}

func (a *arc) evictOne(inB2 bool) {
	var victim *Entry
	fromT1 := a.t1.len > 0 && (a.t1.bytes > a.p || (inB2 && a.t1.bytes == a.p) || a.t2.len == 0)
	if fromT1 {
		victim = a.t1.back()
		a.t1.remove(victim)
	} else {
		victim = a.t2.back()
		a.t2.remove(victim)
	}
	delete(a.items, victim.Key)

	// Record a lightweight ghost entry (no Value reference kept).
	ghost := &Entry{Key: victim.Key, size: victim.size, inT2: !fromT1}
	if fromT1 {
		a.b1.pushFront(ghost)
	} else {
		a.b2.pushFront(ghost)
	}
	a.ghosts[ghost.Key] = ghost

	a.onEvict(victim)
}

func (a *arc) trimGhosts() {
	for a.t1.bytes+a.b1.bytes > a.maxBytes && a.b1.len > 0 {
		g := a.b1.back()
		a.b1.remove(g)
		delete(a.ghosts, g.Key)
	}
	for a.b1.bytes+a.b2.bytes > a.maxBytes {
		if a.b2.len > 0 && (a.b2.bytes >= a.b1.bytes || a.b1.len == 0) {
			g := a.b2.back()
			a.b2.remove(g)
			delete(a.ghosts, g.Key)
		} else if a.b1.len > 0 {
			g := a.b1.back()
			a.b1.remove(g)
			delete(a.ghosts, g.Key)
		} else {
			break
		}
	}
}
