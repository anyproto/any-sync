package ocache2

import "slices"

type ticket[F, C any] struct {
	done     chan struct{}
	shared   *F
	claiming *C
}

type keyLocks[K comparable, F, C any] map[K][]*ticket[F, C]

func (l keyLocks[K, F, C]) front(key K) *ticket[F, C] {
	q := l[key]
	if len(q) == 0 {
		return nil
	}
	return q[0]
}

func (l keyLocks[K, F, C]) reserve(key K) (self, pred *ticket[F, C]) {
	self = &ticket[F, C]{done: make(chan struct{})}
	q := l[key]
	if len(q) > 0 {
		pred = q[len(q)-1]
	}
	l[key] = append(q, self)
	return self, pred
}

func (l keyLocks[K, F, C]) try(key K) *ticket[F, C] {
	if len(l[key]) > 0 {
		return nil
	}
	self := &ticket[F, C]{done: make(chan struct{})}
	l[key] = []*ticket[F, C]{self}
	return self
}

func (l keyLocks[K, F, C]) share(key K, shared *F) *ticket[F, C] {
	self := &ticket[F, C]{
		done:   make(chan struct{}),
		shared: shared,
	}
	l[key] = []*ticket[F, C]{self}
	return self
}

func (l keyLocks[K, F, C]) revoke(key K) *F {
	q := l[key]
	if len(q) == 0 || q[0].shared == nil {
		return nil
	}
	shared := q[0].shared
	q[0].shared = nil
	return shared
}

func (l keyLocks[K, F, C]) predecessorDone(key K, self *ticket[F, C]) <-chan struct{} {
	q := l[key]
	idx := slices.Index(q, self)
	if idx <= 0 {
		return nil
	}
	return q[idx-1].done
}

func (l keyLocks[K, F, C]) leave(key K, self *ticket[F, C]) {
	q := l[key]
	idx := slices.Index(q, self)
	if idx < 0 {
		return
	}
	if len(q) == 1 {
		q[0] = nil
		delete(l, key)
	} else {
		var next []*ticket[F, C]
		if idx == 0 {
			q[0] = nil
			next = q[1:]
		} else {
			next = slices.Delete(q, idx, idx+1)
		}
		if cap(next) > 16 && len(next) <= cap(next)/4 {
			next = slices.Clone(next)
		}
		l[key] = next
	}
	self.claiming = nil
	close(self.done)
}
