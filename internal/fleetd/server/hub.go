package server

import "sync"

// maxWaits is how many requests of one host may wait at a time. A further one
// ends the oldest, whose connection is probably dead.
const maxWaits = 4

// hub wakes the requests that wait for a change.
type hub struct {
	mu    sync.Mutex
	waits map[string][]*wait
	// onChange, if set, is told of every change. It must not block.
	onChange func()
}

// wait is one waiting request. wake holds at most one signal, so a change
// that comes while the request is looking is not lost.
type wait struct {
	host string
	wake chan struct{}
	gone chan struct{}
}

func newHub() *hub { return &hub{waits: map[string][]*wait{}} }

// join registers a request. Everything that changes afterwards wakes it, so
// it must be called before the state is read.
func (b *hub) join(host string) *wait {
	w := &wait{host: host, wake: make(chan struct{}, 1), gone: make(chan struct{})}
	b.mu.Lock()
	defer b.mu.Unlock()
	l := b.waits[host]
	if len(l) >= maxWaits {
		close(l[0].gone)
		l = l[1:]
	}
	b.waits[host] = append(l[:len(l):len(l)], w)
	return w
}

func (b *hub) leave(w *wait) {
	b.mu.Lock()
	defer b.mu.Unlock()
	l := b.waits[w.host]
	for i := range l {
		if l[i] == w {
			l = append(l[:i:i], l[i+1:]...)
			break
		}
	}
	if len(l) == 0 {
		delete(b.waits, w.host)
	} else {
		b.waits[w.host] = l
	}
}

// changed wakes a host's requests.
func (b *hub) changed(host string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.told()
	for _, w := range b.waits[host] {
		w.signal()
	}
}

// allChanged wakes every request.
func (b *hub) allChanged() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.told()
	for _, l := range b.waits {
		for _, w := range l {
			w.signal()
		}
	}
}

func (b *hub) told() {
	if b.onChange != nil {
		b.onChange()
	}
}

func (w *wait) signal() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}
