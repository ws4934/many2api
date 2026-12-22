package musereg

import (
	"context"
	"errors"
	"fmt"
	"time"

	accountdomain "github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/repository"
)

// Count starts before any external work. Concurrent callers may prune the
// same expired IDs, but the capacity check and reservation are atomic.
func (s *Service) reserveStart(ctx context.Context) error {
	s.mu.Lock()
	ids := make([]string, 0, len(s.active))
	for id := range s.active {
		ids = append(ids, id)
	}
	s.mu.Unlock()
	now := s.now()
	var stale []string
	if reader, ok := s.sessions.(interface {
		ActiveTaskIDs(context.Context, []string, time.Time) ([]string, error)
	}); ok && len(ids) > 0 {
		live, err := reader.ActiveTaskIDs(ctx, ids, now)
		if err == nil {
			active := make(map[string]bool, len(live))
			for _, id := range live {
				active[id] = true
			}
			for _, id := range ids {
				if !active[id] {
					stale = append(stale, id)
				}
			}
		}
	} else {
		for _, id := range ids {
			if record, err := s.sessions.Get(ctx, id, now); errors.Is(err, repository.ErrNotFound) || err == nil && record.Finished {
				stale = append(stale, id)
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Only prune IDs from the original snapshot. A storage error frees no slots.
	for _, id := range stale {
		delete(s.active, id)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if limit := s.cfg.MaxConcurrent; limit > 0 && len(s.active)+s.starting >= limit {
		return InputError(fmt.Sprintf("同时进行的 Muse 注册会话已达上限（%d）", limit))
	}
	s.starting++
	return nil
}

func (s *Service) releaseStart() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.starting--
}

// Pool logins share access checks and history with registrations. The
// separate account-management dialog refreshes an existing account only.
func (p *sessionPayload) trackedAccess() bool {
	return p.Kind == "register" || (p.Kind == "login" && p.LoginApproved)
}

func (s *Service) failSession(ctx context.Context, session accountdomain.AuthSession, p *sessionPayload, code string) (SessionView, error) {
	p.Status, p.ErrorCode = "failed", code
	return s.finishSession(ctx, session, p)
}

func (s *Service) finishSession(ctx context.Context, session accountdomain.AuthSession, payload *sessionPayload) (SessionView, error) {
	defer s.cleanupSessionRuntime(session.ID)
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	// Saving a terminal session deliberately strips the proxy snapshot.
	reg := payload.Reg
	if payload.Startup != nil && payload.Startup.FinishedAt == 0 {
		payload.Startup.FinishedAt = s.now().UnixMilli()
	}
	// A child failure must not overwrite an already committed registration.
	// Conversely a provisional access snapshot is not authoritative after an
	// identity conflict, cancellation or failed save.
	if payload.trackedAccess() && payload.Registered == nil {
		switch payload.Status {
		case "cancelled":
			payload.RegistrationResult = "cancelled"
		case "failed":
			payload.RegistrationResult = "failed"
		case "done":
			if payload.RegistrationResult == "" && payload.Result == nil {
				payload.RegistrationResult = recordResult(reg, false)
			}
		}
	}
	legacyUnsaved := payload.Kind == "register" && !payload.LoginApproved && payload.AccountID == 0 && payload.RecordID == "" && payload.Status != "cancelled"
	if payload.Status == "blocked" && payload.Registered == nil && payload.Kind != "rebind" {
		_, payload.RegistrationResult = failureDecision(payload.ErrorCode)
	}
	// A verification requirement is a completed access check, not an
	// error. Its own receipt remains useful even when no account is saved.
	if payload.Status == "done" && (payload.Kind == "login" || payload.Kind == "register") && reg != nil && reg.AccessResponse != nil {
		payload.Upstream = reg.AccessResponse
	}
	if payload.RegistrationResult == "waitlist" && payload.Upstream != nil && payload.Upstream.Verification.Kind == "ccv" {
		payload.Events = append(payload.Events, sessionEvent{State: "waitlist_verification", At: s.now()})
	}
	if err := s.saveSession(saveCtx, session, payload); err != nil {
		return SessionView{}, err
	}
	if payload.ErrorCode != "" {
		s.logger.Warn("muse_session_failed", "task_id", session.ID, "kind", payload.Kind, "error_code", payload.ErrorCode, "reason", failureMessage(payload.ErrorCode, payload.Upstream.HTTPStatus()))
	}
	if legacyUnsaved {
		s.recordOutcome(session.ID, reg, payload.RegistrationResult)
	}
	return s.view(session, payload), nil
}

func (s *Service) Get(ctx context.Context, sessionID string, adminID uint64) (SessionView, error) {
	session, payload, err := s.loadSession(ctx, sessionID, adminID)
	if err != nil {
		return SessionView{}, err
	}
	return s.view(session, payload), nil
}
