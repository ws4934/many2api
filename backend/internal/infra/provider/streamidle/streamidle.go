package streamidle

import (
	"context"
	"io"
	"sync"
	"time"

	"github.com/chenyme/grok2api/backend/internal/pkg/neterror"
)

// ReadCloser enforces inactivity on the owning request, never on a shared
// HTTP/2 connection. A terminal Read or Close permanently disarms the timer.
type ReadCloser struct {
	io.ReadCloser
	idle                         time.Duration
	cancel                       context.CancelCauseFunc
	mu                           sync.Mutex
	timer                        *time.Timer
	deadline                     time.Time
	observed, timedOut, finished bool
	closeOnce                    sync.Once
	closeErr                     error
}

func New(body io.ReadCloser, idle time.Duration, cancel context.CancelCauseFunc) *ReadCloser {
	r := &ReadCloser{ReadCloser: body, idle: idle, cancel: cancel, deadline: time.Now().Add(idle)}
	r.timer = time.AfterFunc(idle, r.expire)
	return r
}

// Recheck the deadline rather than resetting the timer on every small chunk.
// A callback already queued when a read makes progress must not cancel it.
func (r *ReadCloser) expire() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.finished {
		return
	}
	if remaining := time.Until(r.deadline); remaining > 0 {
		r.timer.Reset(remaining)
		return
	}
	r.finished, r.timedOut = true, true
	r.cancel(neterror.ErrUpstreamStreamIdleTimeout)
}

func (r *ReadCloser) Read(buffer []byte) (int, error) {
	n, err := r.ReadCloser.Read(buffer)
	r.mu.Lock()
	defer r.mu.Unlock()
	if n > 0 {
		r.observed = true
		if !r.finished {
			r.deadline = time.Now().Add(r.idle)
		}
	}
	if err != nil {
		if !r.finished {
			r.finished = true
			r.timer.Stop()
		}
		if r.timedOut {
			return n, &neterror.IdleTimeoutError{DataObserved: r.observed}
		}
	}
	return n, err
}

func (r *ReadCloser) Close() error {
	r.closeOnce.Do(func() {
		r.mu.Lock()
		r.finished = true
		r.timer.Stop()
		r.mu.Unlock()
		r.cancel(nil)
		r.closeErr = r.ReadCloser.Close()
	})
	return r.closeErr
}

func (r *ReadCloser) TimedOut() bool { r.mu.Lock(); defer r.mu.Unlock(); return r.timedOut }
