package musereg

import (
	"context"
	"strings"

	museregister "github.com/chenyme/grok2api/backend/internal/infra/provider/muse/register"
)

func (p *sessionPayload) existingAddress() bool {
	return p.Reg.HasMuseAccount || strings.EqualFold(p.Reg.Flow, "login")
}

func (p *sessionPayload) awaitLogin() {
	p.Status = "awaiting_login"
	// Consent to register a new account is not consent to modify an existing one.
	p.FollowUp, p.InviteCodes = nil, nil
	p.Profile = museregister.RegistrationProfile{}
	if p.Reg.Existing {
		p.Baseline = nil
	}
}

// ContinueLogin authorizes only a single registration's existing account.
// Reuse the dispatched OTP (or the already confirmed session) exactly once.
func (s *Service) ContinueLogin(ctx context.Context, id string, adminID uint64) (SessionView, error) {
	unlock := s.sessionLock(id)
	session, p, err := s.loadSession(ctx, id, adminID)
	if err != nil {
		unlock()
		return SessionView{}, err
	}
	if p.Kind != "register" || session.TaskType != "register" || p.Status != "awaiting_login" {
		unlock()
		return s.view(session, p), ErrSessionDone
	}
	cfg, registrar := s.snapshot()
	p.LoginApproved = true
	p.Events = append(p.Events, sessionEvent{State: "login_approved", At: s.now()})
	switch {
	case p.Reg.Existing:
		p.Status = "confirming"
	case p.ManualFallback || p.EmailProvider == "manual":
		p.Status = "awaiting_otp"
	default:
		p.Status = "auto_waiting"
		now := s.now()
		p.Deadline = now.Add(min(cfg.OTPTimeout, session.ExpiresAt.Sub(now)))
	}
	if err := s.saveSession(ctx, session, p); err != nil {
		unlock()
		return SessionView{}, err
	}
	s.progress(adminID, id)("login_approved")
	if p.Reg.Existing {
		defer unlock()
		ctx, cancel := context.WithTimeout(ctx, min(confirmationBudget, session.ExpiresAt.Sub(s.now())))
		defer cancel()
		return s.confirmRegistration(ctx, session, p, registrar, "")
	}
	unlock()
	if p.Status == "auto_waiting" {
		s.resumeMailbox(ctx, session, p)
	}
	return s.view(session, p), nil
}
