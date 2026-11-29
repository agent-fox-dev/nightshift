package keylock_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/agent-fox-dev/nightshift/internal/keylock"
)

func TestMap_HoldsOneKeyWithoutHoldingAnother(t *testing.T) {
	t.Parallel()
	var m keylock.Map[string]
	release := m.Lock("a")

	m.Lock("b")() // another key is free

	got := make(chan struct{})
	go func() {
		defer m.Lock("a")()
		close(got)
	}()
	select {
	case <-got:
		t.Fatal("a second caller took the held key")
	case <-time.After(20 * time.Millisecond):
	}
	release()
	<-got
}

func TestCtx_GivesUpAWaitTheContextEnds(t *testing.T) {
	t.Parallel()
	var c keylock.Ctx[int64]
	waited := make(chan int64, 1)
	c.Waiting = func(k int64) { waited <- k }
	release, err := c.Lock(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if other, err := c.Lock(context.Background(), 2); err != nil {
		t.Fatalf("another key: %v", err)
	} else {
		other()
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := c.Lock(ctx, 1)
		done <- err
	}()
	if k := <-waited; k != 1 {
		t.Errorf("Waiting was called with %d, want 1", k)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("the wait ended with %v, want context.Canceled", err)
	}

	release()
	again, err := c.Lock(context.Background(), 1)
	if err != nil {
		t.Fatalf("after the release: %v", err)
	}
	again()
}
