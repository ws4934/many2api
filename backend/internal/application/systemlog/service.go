package systemlog

import (
	"context"
	"errors"
	"sync"
	"time"

	logdomain "github.com/chenyme/grok2api/backend/internal/domain/systemlog"
	"github.com/chenyme/grok2api/backend/internal/pkg/diagnostic"
	"github.com/chenyme/grok2api/backend/internal/repository"
)

const (
	RetentionDays = logdomain.RetentionDays
	MaxEntries    = logdomain.MaxEntries
	queueCapacity = 1024
	batchSize     = 100
)

type Status struct {
	QueueDepth    int        `json:"queueDepth"`
	Dropped       uint64     `json:"dropped"`
	WriteFailures uint64     `json:"writeFailures"`
	LastError     string     `json:"lastError"`
	LastFailureAt *time.Time `json:"lastFailureAt"`
	LastSavedAt   *time.Time `json:"lastSavedAt"`
	RetentionDays int        `json:"retentionDays"`
	MaxEntries    int        `json:"maxEntries"`
}

type clearResult struct {
	count int64
	err   error
}

type logWork struct {
	entry logdomain.Entry
	clear chan clearResult
	ctx   context.Context
}

// Service isolates logging IO from inference. Full queues and failed writes are
// counted rather than blocking the request or recursively logging a sink error.
type Service struct {
	repo       repository.SystemLogRepository
	queue      chan logWork
	stop, done chan struct{}
	mu         sync.Mutex
	closed     bool
	status     Status
}

func NewService(repo repository.SystemLogRepository) *Service {
	s := &Service{repo: repo, queue: make(chan logWork, queueCapacity), stop: make(chan struct{}), done: make(chan struct{})}
	go s.run()
	return s
}

func (s *Service) Enqueue(entry logdomain.Entry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	select {
	case s.queue <- logWork{entry: entry}:
	default:
		s.status.Dropped++
	}
}

func (s *Service) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	result := s.status
	result.QueueDepth = len(s.queue)
	result.RetentionDays = RetentionDays
	result.MaxEntries = MaxEntries
	return result
}

func (s *Service) List(ctx context.Context, query logdomain.Query) ([]logdomain.Entry, bool, error) {
	return s.repo.ListSystemLogs(ctx, query)
}

// Clear runs on the writer's FIFO so an older buffered batch cannot be
// inserted after the DELETE. Producers remain non-blocking during the delete.
func (s *Service) Clear(ctx context.Context) (int64, error) {
	reply := make(chan clearResult, 1)
	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	case <-s.stop:
		return 0, errors.New("system log writer stopped")
	case s.queue <- logWork{ctx: ctx, clear: reply}:
	}
	select {
	case result := <-reply:
		return result.count, result.err
	case <-ctx.Done():
		return 0, ctx.Err()
	case <-s.done:
		return 0, errors.New("system log writer stopped")
	}
}

func (s *Service) Close() {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		close(s.stop)
	}
	s.mu.Unlock()
	<-s.done
}

func (s *Service) run() {
	defer close(s.done)
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	retentionTicker := time.NewTicker(time.Minute)
	defer retentionTicker.Stop()
	pending := make([]logdomain.Entry, 0, batchSize)
	flush := func() {
		if len(pending) == 0 {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		err := s.repo.AppendSystemLogs(ctx, pending)
		cancel()
		now := time.Now().UTC()
		s.mu.Lock()
		if err != nil {
			s.status.Dropped += uint64(len(pending))
			s.status.WriteFailures++
			s.status.LastError = diagnostic.Text(err.Error(), 1024)
			s.status.LastFailureAt = &now
		} else {
			s.status.LastSavedAt = &now
		}
		s.mu.Unlock()
		pending = pending[:0]
	}
	handle := func(work logWork) {
		if work.clear == nil {
			pending = append(pending, work.entry)
			if len(pending) >= batchSize {
				flush()
			}
			return
		}
		ctx, cancel := context.WithTimeout(work.ctx, 5*time.Second)
		defer cancel()
		count, err := s.repo.ClearSystemLogs(ctx)
		if err == nil {
			count += int64(len(pending))
			clear(pending)
			pending = pending[:0]
			s.mu.Lock()
			s.status.LastSavedAt = nil
			s.mu.Unlock()
		}
		work.clear <- clearResult{count, err}
	}
	prune := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if err := s.repo.PruneSystemLogs(ctx, time.Now().UTC().AddDate(0, 0, -RetentionDays), MaxEntries); err != nil {
			now := time.Now().UTC()
			s.mu.Lock()
			s.status.WriteFailures++
			s.status.LastError = diagnostic.Text(err.Error(), 1024)
			s.status.LastFailureAt = &now
			s.mu.Unlock()
		}
	}
	// Appends enforce retention atomically. Also prune during idle periods.
	prune()
	for {
		select {
		case work := <-s.queue:
			handle(work)
		case <-ticker.C:
			if len(pending) > 0 {
				flush()
			}
		case <-retentionTicker.C:
			prune()
		case <-s.stop:
			for {
				select {
				case work := <-s.queue:
					handle(work)
				default:
					flush()
					return
				}
			}
		}
	}
}
