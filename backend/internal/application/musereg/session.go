package musereg

import (
	"context"
	"errors"
	"fmt"
	"strings"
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

// SubmitOTP confirms the OTP and completes registration synchronously.
func (s *Service) SubmitOTP(ctx context.Context, sessionID string, adminID uint64, code string) (SessionView, error) {
	session, payload, err := s.loadSession(ctx, sessionID, adminID)
	if err != nil {
		return SessionView{}, err
	}
	if payload.Status != "awaiting_otp" && payload.Status != "auto_waiting" {
		return s.view(session, payload), ErrSessionDone
	}
	if strings.TrimSpace(code) == "" {
		return s.view(session, payload), InputError("缺少验证码")
	}
	return s.completeSession(ctx, sessionID, adminID, strings.TrimSpace(code), false)
}

func (s *Service) completeSession(ctx context.Context, sessionID string, adminID uint64, code string, automatic bool) (SessionView, error) {
	_, registrar := s.snapshot()
	unlock := s.sessionLock(sessionID)
	defer unlock()
	session, payload, err := s.loadSession(ctx, sessionID, adminID)
	if err != nil {
		return SessionView{}, err
	}
	if payload.Status != "auto_waiting" && (automatic || payload.Status != "awaiting_otp") {
		return s.view(session, payload), ErrSessionDone
	}
	// One budget covers the whole confirmation, including all page requests.
	// Terminal writes use their own bounded context in finishSession.
	ctx, cancel := context.WithTimeout(ctx, min(confirmationBudget, session.ExpiresAt.Sub(s.now())))
	defer cancel()
	payload.Status = "confirming"
	payload.ErrorCode = ""
	if err := s.saveSession(ctx, session, payload); err != nil {
		return SessionView{}, err
	}
	if payload.RecordID != "" {
		var change accountdomain.MuseRecordUpdate
		if automatic {
			change.Earlier = []accountdomain.MuseRecordEvent{{Step: "code_received", At: s.now()}}
		}
		step := "confirming"
		if payload.Kind == "rebind" {
			step = "rebind_confirming"
			payload.Reg.Progress = s.progress(adminID, payload.RecordID)
		}
		s.trace(adminID, payload.RecordID, step, change)
	}
	switch payload.Kind {
	case "login":
		if payload.LoginApproved && payload.AccountID == 0 {
			return s.confirmRegistration(ctx, session, payload, registrar, loginInput{code: code})
		}
		return s.confirmLogin(ctx, session, payload, registrar, loginInput{code: code})
	case "rebind":
		return s.confirmRebind(ctx, session, payload, registrar, code)
	case "register":
		if payload.LoginApproved && payload.AccountID != 0 {
			return s.confirmLogin(ctx, session, payload, registrar, loginInput{code: code})
		}
		return s.confirmRegistration(ctx, session, payload, registrar, loginInput{code: code})
	default:
		return SessionView{}, ErrSessionStorage
	}
}

// Pool logins share access checks and history with registrations. The
// separate account-management dialog refreshes an existing account only.
func (p *sessionPayload) trackedAccess() bool {
	return p.Kind == "register" || (p.Kind == "login" && p.LoginApproved)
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
	// A finished task can have a known access result without a local account.
	unsaved := payload.trackedAccess() && payload.Registered == nil && (payload.AccountID == 0 || payload.LoginApproved && payload.Reservation != "") && payload.Status != "cancelled"
	legacyUnsaved := unsaved && payload.RecordID == ""
	if unsaved {
		payload.RegistrationResult = recordResult(reg, false)
	} else if payload.trackedAccess() && payload.Registered == nil && payload.Status == "cancelled" {
		payload.RegistrationResult = "cancelled"
	}
	if payload.RegistrationResult == "waitlist" && reg.Checkpoint == "checkpoint" {
		payload.Events = append(payload.Events, sessionEvent{State: "waitlist_verification", At: s.now()})
	}
	if err := s.saveSession(saveCtx, session, payload); err != nil {
		return SessionView{}, err
	}
	if payload.ErrorCode != "" {
		s.logger.Warn("muse_session_failed", "task_id", session.ID, "kind", payload.Kind, "error_code", payload.ErrorCode, "reason", failureMessage(payload.ErrorCode, payload.Upstream.HTTPStatus()))
	}
	if legacyUnsaved {
		s.recordRegistration(session.ID, reg, false)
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

func (s *Service) Cancel(ctx context.Context, sessionID string, adminID uint64) (SessionView, error) {
	unlock := s.sessionLock(sessionID)
	defer unlock()
	session, payload, err := s.loadSession(ctx, sessionID, adminID)
	if err != nil {
		return SessionView{}, err
	}
	if payload.Status == "sending_otp" || payload.Status == "confirming" || payload.Status == "resending" || payload.Status == "rebind_starting" {
		return s.view(session, payload), ErrSessionDone
	}
	if !terminal(payload.Status) {
		payload.Status = "cancelled"
		return s.finishSession(ctx, session, payload)
	}
	s.cleanupSessionRuntime(sessionID)
	return s.view(session, payload), nil
}

// ResendOTP sends the OTP again for a manual session (or before auto timeout).
func (s *Service) ResendOTP(ctx context.Context, sessionID string, adminID uint64) (SessionView, error) {
	_, registrar := s.snapshot()
	unlock := s.sessionLock(sessionID)
	defer unlock()
	session, payload, err := s.loadSession(ctx, sessionID, adminID)
	if err != nil {
		return SessionView{}, err
	}
	if payload.Status != "awaiting_otp" && payload.Status != "auto_waiting" {
		return s.view(session, payload), ErrSessionDone
	}
	if payload.Kind == "rebind" {
		return s.view(session, payload), InputError("换绑会话不支持重发验证码，请重新发起换绑")
	}
	previous := payload.Status
	payload.Status = "resending"
	if err := s.saveSession(ctx, session, payload); err != nil {
		return SessionView{}, err
	}
	payload.Status = previous
	s.progress(adminID, payload.RecordID)("resending")
	if dispatch, err := registrar.ResendOTP(ctx, payload.Reg, discardProviderLog); err != nil {
		problem := classifyProviderFailure(err, "muse_resend_failed")
		payload.ErrorCode, payload.Upstream = "muse_resend_failed", problem.upstream
		s.progress(adminID, payload.RecordID)("resend_failed")
	} else {
		if payload.Startup != nil {
			payload.Startup.DispatchPending = dispatch.DispatchPending
			payload.Startup.Sent = !dispatch.DispatchPending
		}
		s.progress(adminID, payload.RecordID)(dispatch.DispatchStep())
		payload.ErrorCode, payload.Upstream = "", nil
		if session.TaskType == "register" && !payload.LoginApproved && payload.existingAddress() {
			payload.awaitLogin()
		}
	}
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.saveSession(saveCtx, session, payload); err != nil {
		return SessionView{}, err
	}
	if payload.Status == "awaiting_login" {
		s.stopPolling(sessionID, nil)
		s.progress(adminID, payload.RecordID)(payload.Status)
	}
	return s.view(session, payload), nil
}
