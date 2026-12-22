package musereg

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/infra/emailprovider"
)

// Hand the inbox to a single worker only after the waiting phase commits.
// Switching from startup to polling is one runtime operation: recovery must
// never see a provider without its cancel function, or vice versa.
func (s *Service) activateSession(session account.AuthSession, p *sessionPayload, emailProv emailprovider.Provider) {
	sessionID, adminID := session.ID, session.AdminID
	s.mu.Lock()
	s.active[sessionID] = struct{}{}
	if p.Status != "auto_waiting" {
		delete(s.cancels, sessionID)
		s.mu.Unlock()
		_ = emailProv.Close()
		return
	}
	ctx, cancel := context.WithCancel(s.workerContext())
	s.providers[sessionID] = emailProv
	s.cancels[sessionID] = cancel
	s.mu.Unlock()
	revision := p.revision
	go func() {
		defer s.stopPolling(sessionID, emailProv)
		session, payload, err := s.loadSession(ctx, sessionID, adminID)
		if err != nil || payload.Status != "auto_waiting" || payload.revision != revision {
			return
		}
		// A restart must neither extend nor shorten the original polling window.
		now := s.now()
		remaining := min(payload.Deadline.Sub(now), session.ExpiresAt.Sub(now))
		if remaining <= 0 {
			s.endPolling(sessionID, adminID, revision, "otp_timeout")
			return
		}
		waitCtx, stop := context.WithTimeout(ctx, remaining)
		code, _, err := emailProv.WaitOTP(waitCtx, payload.Reg.Email, payload.Reg.Mailbox, payload.Baseline, payload.Since, remaining, 3*time.Second, "", "")
		if waitCtx.Err() != nil {
			err = waitCtx.Err()
		}
		stop()
		if err != nil || strings.TrimSpace(code) == "" {
			if ctx.Err() == nil || errors.Is(ctx.Err(), context.DeadlineExceeded) {
				reason := "otp_timeout"
				if errors.Is(err, emailprovider.ErrAuthorization) {
					reason = "authorization_failed"
				} else if err != nil && !errors.Is(err, context.DeadlineExceeded) && s.now().Before(payload.Deadline) {
					reason = "mailbox_unavailable"
				}
				s.endPolling(sessionID, adminID, revision, reason)
			}
			return
		}
		// Never write the snapshot captured before waiting: cancellation
		// and a terminal result must win over a late worker.
		if ctx.Err() == nil {
			if _, err := s.executeCommand(ctx, sessionID, adminID, sessionCommand{action: submitCode, value: code, automatic: true, revision: payload.revision}); err != nil && !errors.Is(err, ErrSessionDone) {
				s.logger.Error("muse_registration_state_update_failed")
			}
		}
	}()
}

// Only mailbox failures after confirmed delivery can be handed off. Never
// retry a confirmation or turn an ownership conflict into a manual session.
func (s *Service) endPolling(sessionID string, adminID, revision uint64, code string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	unlock := s.sessionLock(sessionID)
	defer unlock()
	session, payload, err := s.loadSession(ctx, sessionID, adminID)
	if err != nil {
		return
	}
	if payload.Status != "auto_waiting" || payload.revision != revision {
		return
	}
	if code == "otp_timeout" || code == "authorization_failed" || code == "mailbox_unavailable" {
		payload.Status, payload.ErrorCode, payload.ManualFallback = "awaiting_otp", "", true
		payload.ManualReason = code
		payload.Baseline = nil
		payload.Deadline = time.Time{}
		if err := s.saveSession(ctx, session, payload); err != nil {
			s.logger.Error("muse_manual_handoff_failed")
			return
		}
		s.trace(adminID, payload.RecordID, "manual_required", account.MuseRecordUpdate{Event: account.MuseRecordEvent{Reason: code}})
		return
	}
	payload.Status = "failed"
	payload.ErrorCode = code
	if _, err := s.finishSession(ctx, session, payload); err != nil {
		s.logger.Error("muse_registration_state_update_failed")
	}
}
