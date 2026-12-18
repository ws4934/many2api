package gateway

import (
	"container/list"
	"context"
	"sync"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/clientkey"
	"github.com/chenyme/grok2api/backend/internal/domain/media"
)

// Media requests own their wait budget. Each pass through the regular,
// segmented or pinned selector is a non-blocking attempt, not another wait.
type mediaTryKey struct{}

func mediaTry(ctx context.Context) context.Context {
	return context.WithValue(ctx, mediaTryKey{}, true)
}

func (s *Selector) requestCapacityWait(ctx context.Context) time.Duration {
	if ctx.Value(mediaTryKey{}) != nil {
		return 0
	}
	_, _, _, wait := s.routingConfig()
	return wait
}

func (s *Selector) UpdateImageCapacityWait(d time.Duration) {
	s.configMu.Lock()
	s.imageCapacityWait = d
	s.configMu.Unlock()
}

// Waiters stay on the request/worker goroutine. The limiter remains the
// authority across instances; a notification is only a hint to reselect.
type mediaWaitQueue struct {
	mu      sync.Mutex
	waiters list.List
}
type mediaWaiter struct {
	jobID    string
	eligible map[uint64]bool
	wake     chan uint64
}

func (q *mediaWaitQueue) notify(accountID uint64) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for e := q.waiters.Front(); e != nil; e = e.Next() {
		w := e.Value.(*mediaWaiter)
		if w.eligible[accountID] {
			select {
			case w.wake <- accountID:
				return
			default:
			}
		}
	}
}

func (q *mediaWaitQueue) cancel(jobID string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for e := q.waiters.Front(); e != nil; e = e.Next() {
		w := e.Value.(*mediaWaiter)
		if w.jobID == jobID {
			q.waiters.Remove(e)
			close(w.wake)
			return
		}
	}
}

// The primary draws of a single request share a budget. Parallel speculative
// siblings never enter this queue: they return their slots for the next round.
type mediaAdmission struct {
	budget time.Duration // video jobs wait independently of synchronous HTTP requests
	waited time.Duration
	stats  *media.ImageScheduling
	jobID  string
	onWait func(*media.ImageScheduling) error
}

func (session *selectionSession) acquireMedia(ctx context.Context, excluded map[uint64]bool, scope clientkey.AccountScope, admission *mediaAdmission) (*accountLease, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	attempt := mediaTry(ctx)
	lease, err := session.Acquire(attempt, excluded, false)
	if admission == nil || !isSelectionUnavailable(err, SelectionSaturated) {
		return lease, err
	}
	start := time.Now()
	s := session.selector
	s.configMu.RLock()
	wait := s.imageCapacityWait
	if wait == 0 {
		wait = s.capacityWait
	}
	s.configMu.RUnlock()
	if admission.budget > 0 {
		wait = admission.budget
	}
	deadline := start.Add(wait - admission.waited)
	saturated := err
	waitCtx, cancel := context.WithDeadline(attempt, deadline)
	defer cancel()
	stats := &media.ImageScheduling{}
	admission.stats = stats
	defer func() {
		admission.waited += time.Since(start)
		stats.WaitMS = admission.waited.Milliseconds()
	}()
	q := &s.capacityQueue
	w := &mediaWaiter{jobID: admission.jobID, wake: make(chan uint64, 1)}
	var ticket *list.Element
	defer func() {
		if ticket != nil {
			q.mu.Lock()
			q.waiters.Remove(ticket)
			q.mu.Unlock()
		}
	}()
	// The first short recheck covers a release just before registration as
	// well as a saturated concurrency snapshot still in its 25ms cache.
	interval := concurrencySnapshotTTL
	for {
		indexes := session.unexcludedNormalIndexes(excluded)
		stats.Busy, stats.Cooling, stats.QuotaBlocked = len(indexes), session.cooling, session.quotaBlocked
		if !time.Now().Before(deadline) {
			return nil, err
		}
		ids := make(map[uint64]bool, len(indexes))
		for _, i := range indexes {
			ids[session.values[i].Credential.ID] = true
		}
		q.mu.Lock()
		w.eligible = ids
		first := ticket == nil
		if first {
			ticket = q.waiters.PushBack(w)
		}
		q.mu.Unlock()
		if first && admission.onWait != nil {
			if e := admission.onWait(stats); e != nil {
				return nil, e
			}
		}
		timer := time.NewTimer(min(interval, time.Until(deadline)))
		var released uint64
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case id, ok := <-w.wake:
			timer.Stop()
			if !ok {
				return nil, errJobLost
			}
			released = id
		case <-timer.C:
		}
		if e := ctx.Err(); e != nil {
			return nil, e
		}
		if !time.Now().Before(deadline) {
			return nil, err
		}
		interval = 500 * time.Millisecond
		if admission.budget > 0 {
			interval = 2 * time.Second
		}
		// Reapply permissions, cooldowns, local quota consumption and pins
		// after waiting. Never submit on the strength of a release alone.
		next, e := s.beginSelectionSessionForKey(waitCtx, session.provider, session.modelRouteID, session.upstreamModel, session.quotaMode, "", excluded, false, scope)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if waitCtx.Err() != nil {
			return nil, saturated
		}
		if e != nil {
			return nil, e
		}
		next.quotaUnits = session.quotaUnits
		*session = *next
		session.RetryAccount(released)
		lease, err = session.Acquire(waitCtx, excluded, false)
		if waitCtx.Err() != nil {
			lease.Release()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, saturated
		}
		if !isSelectionUnavailable(err, SelectionSaturated) {
			return lease, err
		}
	}
}
