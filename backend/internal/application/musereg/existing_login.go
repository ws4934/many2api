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
