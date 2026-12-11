package eviction

// list is an intrusive doubly linked list of entries that also tracks the
// total size of its members. The zero value is not usable; call init.
type list struct {
	root  Entry
	len   int
	bytes int64
}

func (l *list) init() {
	l.root.next = &l.root
	l.root.prev = &l.root
	l.len = 0
	l.bytes = 0
}

func (l *list) front() *Entry {
	if l.len == 0 {
		return nil
	}
	return l.root.next
}

func (l *list) back() *Entry {
	if l.len == 0 {
		return nil
	}
	return l.root.prev
}

func (l *list) insertAfter(e, at *Entry) {
	e.prev = at
	e.next = at.next
	at.next.prev = e
	at.next = e
	l.len++
	l.bytes += e.size
}

func (l *list) pushFront(e *Entry) { l.insertAfter(e, &l.root) }

func (l *list) pushBack(e *Entry) { l.insertAfter(e, l.root.prev) }

func (l *list) remove(e *Entry) {
	e.prev.next = e.next
	e.next.prev = e.prev
	e.prev, e.next = nil, nil
	l.len--
	l.bytes -= e.size
}

func (l *list) moveToFront(e *Entry) {
	if l.root.next == e {
		return
	}
	e.prev.next = e.next
	e.next.prev = e.prev
	e.prev = &l.root
	e.next = l.root.next
	l.root.next.prev = e
	l.root.next = e
}

// replace puts e at old's position.
func (l *list) replace(old, e *Entry) {
	e.prev, e.next = old.prev, old.next
	old.prev.next = e
	old.next.prev = e
	old.prev, old.next = nil, nil
	l.bytes += e.size - old.size
}

func (l *list) each(fn func(*Entry) bool) bool {
	for e := l.root.next; e != &l.root; e = e.next {
		if !fn(e) {
			return false
		}
	}
	return true
}
