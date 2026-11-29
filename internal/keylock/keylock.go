// Package keylock holds a lock for each key, an item or a workspace, so
// that work on one never waits for work on another. The zero value of
// each type is ready to use.
package keylock

import (
	"context"
	"sync"
)

// Map is a mutex for each key.
type Map[K comparable] struct {
	mu    sync.Mutex
	locks map[K]*sync.Mutex
}

// Lock takes the lock of key and returns its release.
func (m *Map[K]) Lock(key K) func() {
	m.mu.Lock()
	l := m.locks[key]
	if l == nil {
		if m.locks == nil {
			m.locks = map[K]*sync.Mutex{}
		}
		l = &sync.Mutex{}
		m.locks[key] = l
	}
	m.mu.Unlock()
	l.Lock()
	return l.Unlock
}

// Ctx is a lock for each key whose wait a context ends.
type Ctx[K comparable] struct {
	mu    sync.Mutex
	locks map[K]chan struct{}
	// Waiting, when set, is called with a key before a wait for its lock;
	// tests set it.
	Waiting func(K)
}

// Lock takes the lock of key, waiting while another caller has it, and
// returns what gives it back. A wait the context ends returns its error.
func (c *Ctx[K]) Lock(ctx context.Context, key K) (func(), error) {
	c.mu.Lock()
	ch, ok := c.locks[key]
	if !ok {
		if c.locks == nil {
			c.locks = map[K]chan struct{}{}
		}
		ch = make(chan struct{}, 1)
		c.locks[key] = ch
	}
	waiting := c.Waiting
	c.mu.Unlock()
	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	default:
	}
	if waiting != nil {
		waiting(key)
	}
	select {
	case ch <- struct{}{}:
		return func() { <-ch }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
