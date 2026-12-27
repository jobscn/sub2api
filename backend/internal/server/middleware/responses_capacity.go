package middleware

import (
	"container/list"
	"context"
	"sync"
)

// readCapacity is a resizable FIFO weighted semaphore. Existing requests keep
// their reservations across a resize, including when the new limit is lower
// than the current usage. A single large request may own the lane exclusively.
// Physical headroom is checked separately against its FULL size.
type readCapacity struct {
	mu          sync.Mutex
	limit, used int64
	waiters     list.List
}
type readWaiter struct {
	weight int64
	ready  chan struct{}
}

func (q *readCapacity) snapshot() (limit, used int64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.limit, q.used
}
func (q *readCapacity) resize(limit int64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.limit = limit
	q.wake()
}

func (q *readCapacity) fits(n int64) bool {
	return q.used == 0 || n <= q.limit-q.used
}

func (q *readCapacity) TryAcquire(n int64) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.waiters.Len() != 0 || !q.fits(n) {
		return false
	}
	q.used += n
	return true
}

// Growing chunked uploads never wait. A sole owner can grow past the
// target, just like a known-length body with the same final size.
func (q *readCapacity) tryGrow(held, extra int64) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.used != held && (q.waiters.Len() != 0 || !q.fits(extra)) {
		return false
	}
	q.used += extra
	return true
}

func (q *readCapacity) Acquire(ctx context.Context, n int64) error {
	q.mu.Lock()
	if err := ctx.Err(); err != nil {
		q.mu.Unlock()
		return err
	}
	if q.waiters.Len() == 0 && q.fits(n) {
		q.used += n
		q.mu.Unlock()
		return nil
	}
	w := &readWaiter{weight: n, ready: make(chan struct{})}
	e := q.waiters.PushBack(w)
	q.mu.Unlock()
	select {
	case <-w.ready:
		if err := ctx.Err(); err != nil {
			q.Release(n)
			return err
		}
		return nil
	case <-ctx.Done():
		q.mu.Lock()
		select {
		case <-w.ready:
			q.used -= n
		default:
			q.waiters.Remove(e)
		}
		q.wake()
		q.mu.Unlock()
		return ctx.Err()
	}
}

func (q *readCapacity) Release(n int64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.used -= n
	if q.used < 0 {
		panic("responses admission: released more than reserved")
	}
	q.wake()
}

func (q *readCapacity) wake() {
	for q.waiters.Len() > 0 {
		e := q.waiters.Front()
		w := e.Value.(*readWaiter)
		if !q.fits(w.weight) {
			return
		}
		q.waiters.Remove(e)
		q.used += w.weight
		close(w.ready)
	}
}
