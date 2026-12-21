package musereg

import (
	"context"
	"errors"
	"time"

	"github.com/chenyme/grok2api/backend/internal/infra/emailprovider"
)

func (s *Service) startAutoWorker(sessionID string, adminID uint64, emailProv emailprovider.Provider, baseline map[string]struct{}, since time.Time, otpTimeout time.Duration) {
	timeout := otpTimeout + 2*time.Minute
	s.mu.Lock()
	ctx, cancel := context.WithTimeout(s.workerContext(), timeout)
	s.cancels[sessionID] = cancel
	s.mu.Unlock()
	go func() {
		defer s.cleanupSessionRuntime(sessionID)
		_, payload, err := s.loadSession(ctx, sessionID, adminID)
		if err != nil || payload.Status != "auto_waiting" {
			return
		}
		code, _, err := emailProv.WaitOTP(ctx, payload.Reg.Email, payload.Reg.Mailbox, baseline, since, otpTimeout, 3*time.Second, "", "")
		if err != nil {
			if ctx.Err() == nil {
				reason := "otp_timeout"
				if errors.Is(err, emailprovider.ErrAuthorization) {
					reason = "authorization_failed"
				}
				s.failSession(sessionID, adminID, reason)
			}
			return
		}
		// Never write the snapshot captured before waiting: cancellation
		// and a terminal result must win over a late worker.
		if ctx.Err() == nil {
			s.progress(adminID, payload.RecordID)("code_received")
			if _, err := s.completeSession(ctx, sessionID, adminID, code); err != nil && !errors.Is(err, ErrSessionDone) {
				s.logger.Error("muse_registration_state_update_failed")
			}
		}
	}()
}

func (s *Service) failSession(sessionID string, adminID uint64, code string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	unlock := s.sessionLock(sessionID)
	defer unlock()
	session, payload, err := s.loadSession(ctx, sessionID, adminID)
	if err != nil {
		return
	}
	if payload.Status != "auto_waiting" {
		return
	}
	payload.Status = "failed"
	payload.ErrorCode = code
	if _, err := s.finishSession(ctx, session, payload); err != nil {
		s.logger.Error("muse_registration_state_update_failed")
	}
}
