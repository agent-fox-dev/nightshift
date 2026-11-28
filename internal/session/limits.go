package session

import (
	"sync"
	"time"
)

// stallWatch ends a process that writes nothing for a while: every line
// of its output starts the time again, and when it runs out the process
// is ended.
type stallWatch struct {
	d     time.Duration
	mu    sync.Mutex
	timer *time.Timer
	// stopped is set once the process has ended; fired once the watch
	// ended it.
	stopped, fired bool
}

// watchStall starts a watch that calls end when nothing was written for d.
func watchStall(d time.Duration, end func()) *stallWatch {
	w := &stallWatch{d: d}
	w.timer = time.AfterFunc(d, func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.stopped {
			return
		}
		w.fired = true
		end()
	})
	return w
}

// touch starts the time again: the process wrote a line.
func (w *stallWatch) touch() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.stopped && !w.fired {
		w.timer.Reset(w.d)
	}
}

// stop ends the watch and reports whether it ended the process.
func (w *stallWatch) stop() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.stopped = true
	w.timer.Stop()
	return w.fired
}

// overLimit records, when the session's count has reached max, that the
// token limit ended it and the count at which it did. It reports whether
// the session is to be ended now.
func (st *streamState) overLimit(max int64) bool {
	if st.limited {
		return false
	}
	if u := st.usage(); u.Tokens() >= max {
		st.limited, st.limitUsage = true, u
		return true
	}
	return false
}

// bounded is the outcome a bound or an end by the caller gave the
// session, if one did: the token limit, the stall time, or an interrupt.
func (r *run) bounded(st *streamState) (outcome, reason string, ok bool) {
	switch {
	case st.limited:
		r.usage = st.limitUsage
		return Failed, "token limit", true
	case st.stalled && st.outcome.Ended:
		return Failed, "stalled", true
	case st.outcome.Ended:
		return Interrupted, "interrupted", true
	}
	return "", "", false
}
