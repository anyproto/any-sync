package spacestate

import "sync"

// RemoteLoads are the trees whose load asks peers right now. A request of a peer for
// such a tree is not answered from that load: the load may wait for the same peer.
// A nil RemoteLoads holds nothing; a zero one is ready to use.
type RemoteLoads struct {
	mu  sync.Mutex
	ids map[string]int
}

func NewRemoteLoads() *RemoteLoads {
	return &RemoteLoads{ids: make(map[string]int)}
}

// Begin marks the tree until end is called. Loads of one tree are counted.
func (l *RemoteLoads) Begin(id string) (end func()) {
	if l == nil {
		return func() {}
	}
	l.mu.Lock()
	if l.ids == nil {
		l.ids = make(map[string]int)
	}
	l.ids[id]++
	l.mu.Unlock()
	return sync.OnceFunc(func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.ids[id]--; l.ids[id] <= 0 {
			delete(l.ids, id)
		}
	})
}

// Has reports whether a load of the tree asks peers.
func (l *RemoteLoads) Has(id string) bool {
	if l == nil {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.ids[id] > 0
}
