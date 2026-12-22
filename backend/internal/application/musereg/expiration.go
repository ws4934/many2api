package musereg

import (
	"context"
	"errors"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/repository"
)

// Expired work is available only to the finalizer. FinishExpired atomically
// replaces it with a read-only result; interactive deadlines never move.
type expiredStore interface {
	ExpiredWork(context.Context, time.Time) ([]account.AuthSession, error)
	FinishExpired(context.Context, account.AuthSession, time.Time, string, account.MuseRecordUpdate) error
	DiscardExpired(context.Context, account.AuthSession, time.Time) error
}

func (s *Service) finalizeExpired(ctx context.Context, now time.Time) error {
	store, ok := s.sessions.(expiredStore)
	if !ok {
		return nil
	}
	// A lost CAS normally disappears on the next scan. Never spin on a
	// conflicting, permanently uncommittable record.
	var lastID string
	for {
		rows, err := store.ExpiredWork(ctx, now)
		if err != nil || len(rows) == 0 {
			return err
		}
		if rows[0].ID == lastID {
			return errStaleCheckpoint
		}
		lastID = rows[0].ID
		for _, row := range rows {
			if err := ctx.Err(); err != nil {
				return err
			}
			switch row.Kind {
			case batchKind:
				_, task, readErr := s.decodeBatch(ctx, row)
				if readErr != nil {
					err = readErr
				} else {
					err = s.finishExpiredBatch(ctx, row, task)
				}
			case sessionKind:
				_, p, readErr := s.decodeSession(row)
				if readErr != nil {
					err = errInvalidEnvelope
				} else {
					err = s.finishInterrupted(ctx, row, p)
				}
			}
			if errors.Is(err, errInvalidEnvelope) {
				s.logger.Warn("muse_expired_envelope_invalid", "task_id", row.ID)
				err = store.DiscardExpired(ctx, row, now)
			}
			if err != nil && !errors.Is(err, errStaleCheckpoint) && !errors.Is(err, repository.ErrConflict) {
				return err
			}
		}
	}
}

func (s *Service) finishExpiredBatch(ctx context.Context, row account.AuthSession, task *batchTask) error {
	// Expiry is not permission to dispatch queued work. Read every committed
	// child first, including any result recovered in this same sweep.
	allCancelled := true
	for _, item := range task.Items {
		if !terminal(item.State) {
			switch {
			case item.State == "pending":
				item.State, item.RegistrationResult = "cancelled", "cancelled"
				s.trace(task.AdminID, item.SessionID, "cancelled", account.MuseRecordUpdate{Finish: true, Result: "cancelled"})
			default:
				child, err := s.Get(ctx, item.SessionID, task.AdminID)
				if errors.Is(err, ErrSessionNotFound) {
					child, err = s.recoverBatchChild(ctx, task.AdminID, item)
				}
				if errors.Is(err, ErrSessionNotFound) {
					item.State, item.RegistrationResult, item.ErrorCode = "failed", "failed", "session_expired"
					item.ErrorMessage = errorMessages[item.ErrorCode]
				} else if err != nil {
					return err
				} else if terminal(child.State) {
					item.capture(child)
				} else {
					return ErrSessionStorage
				}
			}
		}
		allCancelled = allCancelled && item.State == "cancelled"
	}
	if allCancelled {
		task.State = "cancelled"
	} else if view := s.batchView(task); view.Failed == view.Total {
		task.State = "failed"
	} else {
		task.State = "done"
	}
	return s.storeBatch(ctx, row, task, false)
}
