// Package keylock holds a lock for each key, an item or a workspace, so
// that work on one never waits for work on another. The zero value of
// each type is ready to use.
package keylock

import (
	"context"
	"sync"
)

// Map is a mutex for each key. A key's mutex is kept only while a caller
// holds it or waits for it, so that a daemon that sees many keys over its
// life keeps none of the ones it is done with.
type Map[K comparable] struct {
	mu    sync.Mutex
	locks map[K]*mutex
}

// mutex is a key's lock and the count of its holder and waiters.
type mutex struct {
	sync.Mutex
	users int
}

// Lock takes the lock of key and returns its release.
func (m *Map[K]) Lock(key K) func() {
	m.mu.Lock()
	l := m.locks[key]
	if l == nil {
		if m.locks == nil {
			m.locks = map[K]*mutex{}
		}
		l = &mutex{}
		m.locks[key] = l
	}
	l.users++
	m.mu.Unlock()
	l.Lock()
	return func() {
		l.Unlock()
		m.mu.Lock()
		if l.users--; l.users == 0 {
			delete(m.locks, key)
		}
		m.mu.Unlock()
	}
}

// Ctx is a lock for each key whose wait a context ends. Like Map's, a
// key's lock is kept only while a caller holds it or waits for it.
type Ctx[K comparable] struct {
	mu    sync.Mutex
	locks map[K]*slot
	// Waiting, when set, is called with a key before a wait for its lock;
	// tests set it.
	Waiting func(K)
}

// slot is a key's lock, held while it holds a value, and the count of its
// holder and waiters.
type slot struct {
	ch    chan struct{}
	users int
}

// Lock takes the lock of key, waiting while another caller has it, and
// returns what gives it back. A wait the context ends returns its error.
func (c *Ctx[K]) Lock(ctx context.Context, key K) (func(), error) {
	c.mu.Lock()
	l := c.locks[key]
	if l == nil {
		if c.locks == nil {
			c.locks = map[K]*slot{}
		}
		l = &slot{ch: make(chan struct{}, 1)}
		c.locks[key] = l
	}
	l.users++
	waiting := c.Waiting
	c.mu.Unlock()
	leave := func() {
		c.mu.Lock()
		if l.users--; l.users == 0 {
			delete(c.locks, key)
		}
		c.mu.Unlock()
	}
	release := func() {
		<-l.ch
		leave()
	}
	select {
	case l.ch <- struct{}{}:
		return release, nil
	default:
	}
	if waiting != nil {
		waiting(key)
	}
	select {
	case l.ch <- struct{}{}:
		return release, nil
	case <-ctx.Done():
		leave()
		return nil, ctx.Err()
	}
}
