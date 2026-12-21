package ocache2

import "slices"

type ticket[F any] struct {
	done   chan struct{}
	shared *F
}

type keyLocks[K comparable, F any] map[K][]*ticket[F]

func (l keyLocks[K, F]) front(key K) *ticket[F] {
	q := l[key]
	if len(q) == 0 {
		return nil
	}
	return q[0]
}

func (l keyLocks[K, F]) reserve(key K) (self, pred *ticket[F]) {
	self = &ticket[F]{done: make(chan struct{})}
	q := l[key]
	if len(q) > 0 {
		pred = q[len(q)-1]
	}
	l[key] = append(q, self)
	return self, pred
}

func (l keyLocks[K, F]) try(key K) *ticket[F] {
	if len(l[key]) > 0 {
		return nil
	}
	self := &ticket[F]{done: make(chan struct{})}
	l[key] = []*ticket[F]{self}
	return self
}

func (l keyLocks[K, F]) share(key K, shared *F) *ticket[F] {
	self := &ticket[F]{
		done:   make(chan struct{}),
		shared: shared,
	}
	l[key] = []*ticket[F]{self}
	return self
}

func (l keyLocks[K, F]) revoke(key K) *F {
	q := l[key]
	if len(q) == 0 || q[0].shared == nil {
		return nil
	}
	shared := q[0].shared
	q[0].shared = nil
	return shared
}

func (l keyLocks[K, F]) predecessorDone(key K, self *ticket[F]) <-chan struct{} {
	q := l[key]
	idx := slices.Index(q, self)
	if idx <= 0 {
		return nil
	}
	return q[idx-1].done
}

func (l keyLocks[K, F]) leave(key K, self *ticket[F]) {
	q := l[key]
	idx := slices.Index(q, self)
	if idx < 0 {
		return
	}
	if len(q) == 1 {
		q[0] = nil
		delete(l, key)
	} else {
		var next []*ticket[F]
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
	close(self.done)
}
