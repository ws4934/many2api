package musereg

import (
	"context"
	"strings"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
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
		return s.confirmRegistration(ctx, session, p, registrar, loginInput{})
	}
	unlock()
	if p.Status == "auto_waiting" {
		s.resumeMailbox(ctx, session, p)
	}
	return s.view(session, p), nil
}

// loginInput is transient. Neither the OTP nor a pending user action is
// replayed from a stored task after a restart.
type loginInput struct {
	code   string
	metaID string
}

func (in loginInput) finish(ctx context.Context, r *museregister.Registrar, reg *museregister.RegistrationState) (*museregister.RegistrationResult, error) {
	if in.metaID != "" {
		return r.SelectAccount(ctx, reg, in.metaID)
	}
	return r.ConfirmLogin(ctx, reg, in.code, discardProviderLog)
}

func (s *Service) awaitAccountSelection(ctx context.Context, session account.AuthSession, p *sessionPayload, err error) (SessionView, error) {
	p.awaitLogin()
	p.Status = "awaiting_account_selection"
	p.Baseline = nil
	p.ManualFallback = false
	p.Upstream = classifyProviderFailure(err, "muse_account_selection_required").upstream
	if p.Startup != nil {
		p.Startup.Sent = true
		p.Startup.DispatchPending = false
	}
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.saveSession(saveCtx, session, p); err != nil {
		return SessionView{}, err
	}
	s.trace(session.AdminID, p.RecordID, p.Status, account.MuseRecordUpdate{LoginOnly: true})
	s.stopPolling(session.ID, nil)
	return s.view(session, p), nil
}

// SelectAccount accepts only the current owner's explicit choice from the
// stored challenge. Checkpoint before the POST, as for OTP confirmation.
func (s *Service) SelectAccount(ctx context.Context, id string, admin uint64, metaID string) (SessionView, error) {
	unlock := s.sessionLock(id)
	defer unlock()
	session, p, err := s.loadSession(ctx, id, admin)
	if err != nil {
		return SessionView{}, err
	}
	if p.Status != "awaiting_account_selection" || (p.Kind != "login" && session.TaskType != "register") {
		return s.view(session, p), ErrSessionDone
	}
	if !p.Reg.CanSelectMetaAccount(metaID) {
		return s.view(session, p), InputError("请选择本次会话中的 Meta 账号")
	}
	if p.Kind == "register" {
		p.LoginApproved = true
	}
	p.Status, p.Upstream, p.ErrorCode = "confirming", nil, ""
	ctx, cancel := context.WithTimeout(ctx, min(confirmationBudget, session.ExpiresAt.Sub(s.now())))
	defer cancel()
	if err := s.saveSession(ctx, session, p); err != nil {
		return SessionView{}, err
	}
	s.progress(admin, p.RecordID)("selecting_account")
	_, r := s.snapshot()
	input := loginInput{metaID: metaID}
	if p.AccountID != 0 {
		return s.confirmLogin(ctx, session, p, r, input)
	}
	return s.confirmRegistration(ctx, session, p, r, input)
}
