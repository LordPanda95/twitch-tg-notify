package monitor

import (
	"context"
	"sync"
)

// locks holds one lock per profile, so profiles never wait for each other.
type locks struct {
	mu   sync.Mutex
	held map[int64]*lock
}

type lock struct {
	busy  chan struct{} // holds a value while locked
	users int
}

func newLocks() *locks { return &locks{held: map[int64]*lock{}} }

func (l *locks) get(id int64) *lock {
	l.mu.Lock()
	defer l.mu.Unlock()
	k := l.held[id]
	if k == nil {
		k = &lock{busy: make(chan struct{}, 1)}
		l.held[id] = k
	}
	k.users++
	return k
}

func (l *locks) put(id int64, k *lock) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if k.users--; k.users == 0 {
		delete(l.held, id)
	}
}

func (l *locks) release(id int64, k *lock) func() {
	return func() { <-k.busy; l.put(id, k) }
}

// try takes a free lock or returns false.
func (l *locks) try(id int64) (unlock func(), ok bool) {
	k := l.get(id)
	select {
	case k.busy <- struct{}{}:
		return l.release(id, k), true
	default:
		l.put(id, k)
		return nil, false
	}
}

// lock waits for the lock.
func (l *locks) lock(ctx context.Context, id int64) (unlock func(), err error) {
	k := l.get(id)
	select {
	case k.busy <- struct{}{}:
		return l.release(id, k), nil
	case <-ctx.Done():
		l.put(id, k)
		return nil, ctx.Err()
	}
}
