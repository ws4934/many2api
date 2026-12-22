package musereg

import (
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

func (p *sessionPayload) waitForOTP(auto bool) {
	if p.Kind == "register" && !p.LoginApproved && (p.AccountID != 0 || p.existingAddress()) {
		p.awaitLogin()
		return
	}
	p.Status = "awaiting_otp"
	if auto {
		p.Status = "auto_waiting"
	}
}
