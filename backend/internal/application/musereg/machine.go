package musereg

import (
	"slices"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
)

// A phase describes work, not product access. "done" can mean waitlisted.
// Commands use the same graph as checkpoints, including after a restart.
type phase struct {
	next    []string
	actions []string
	final   bool
}

var phases = map[string]phase{
	"starting":                   {next: []string{"sending_otp", "awaiting_otp", "auto_waiting", "awaiting_login", "failed", "blocked", "cancelled"}, actions: []string{"cancel"}},
	"sending_otp":                {next: []string{"awaiting_otp", "auto_waiting", "awaiting_login", "failed", "blocked"}},
	"awaiting_login":             {next: []string{"auto_waiting", "awaiting_otp", "confirming", "cancelled"}, actions: []string{"approve_login", "cancel"}},
	"awaiting_account_selection": {next: []string{"confirming", "cancelled"}, actions: []string{"select_account", "cancel"}},
	"auto_waiting":               {next: []string{"confirming", "resending", "awaiting_otp", "failed", "cancelled"}, actions: []string{"submit_otp", "resend", "cancel"}},
	"awaiting_otp":               {next: []string{"confirming", "resending", "cancelled"}, actions: []string{"submit_otp", "resend", "cancel"}},
	"resending":                  {next: []string{"auto_waiting", "awaiting_otp", "awaiting_login", "failed"}},
	"confirming":                 {next: []string{"awaiting_login", "awaiting_account_selection", "rebind_pending", "done", "blocked", "failed"}},
	"rebind_pending":             {next: []string{"rebind_starting", "failed", "cancelled"}, actions: []string{"cancel"}},
	"rebind_starting":            {next: []string{"done", "failed"}},
	"done":                       {final: true},
	"blocked":                    {final: true},
	"failed":                     {final: true},
	"cancelled":                  {final: true},
}

func terminal(status string) bool { return phases[status].final }

func (p *sessionPayload) allows(action string) bool {
	if !slices.Contains(phases[p.Status].actions, action) {
		return false
	}
	switch action {
	case "approve_login":
		return p.Kind == "register" && !p.LoginApproved
	case "select_account":
		return (p.Kind == "register" || p.Kind == "login") && len(p.Reg.MetaAccounts) > 0
	case "resend":
		return p.Kind != "rebind"
	}
	return true
}

func (p *sessionPayload) actions() []string {
	actions := []string{}
	for _, action := range phases[p.Status].actions {
		if p.allows(action) {
			actions = append(actions, action)
		}
	}
	return actions
}

// The source phase is the last successful checkpoint. Revision CAS in the
// store also fences concurrent commands which loaded the same source phase.
func (p *sessionPayload) validTransition() bool {
	from, ok := phases[p.persistedStatus]
	if !ok || from.final {
		return false
	}
	// In-phase writes record progress without issuing another command.
	if p.persistedStatus == p.Status {
		return true
	}
	if !slices.Contains(from.next, p.Status) {
		return false
	}
	switch p.Status {
	case "awaiting_login", "rebind_pending", "rebind_starting":
		return p.Kind == "register" && !p.LoginApproved
	case "awaiting_account_selection":
		return p.allows("select_account")
	case "resending":
		return p.Kind != "rebind"
	}
	return true
}

// Interpret only definitive access decisions. A failed session or credential
// write must never become success just because an earlier check passed.
func (p *sessionPayload) resolveAccessError(err error, login bool) {
	fallback := "muse_registration_failed"
	if login {
		fallback = "muse_login_failed"
	}
	p.failProvider(err, fallback)
	if p.trackedAccess() {
		switch p.ErrorCode {
		case "muse_login_access_failed":
			p.ErrorCode = "muse_access_failed"
		case "muse_login_session_failed":
			p.ErrorCode = "muse_session_failed"
		}
	}
	switch p.ErrorCode {
	case "geo_blocked", "muse_access_failed", "muse_login_access_failed":
		if p.Reg.Outcome == account.MuseWaitlist || p.Reg.Outcome == account.MuseCheckpoint {
			p.Status, p.RegistrationResult, p.ErrorCode = "done", recordResult(p.Reg, false), ""
		} else if p.ErrorCode == "geo_blocked" {
			p.Status = "blocked"
		}
	case "already_registered":
		p.Status = "blocked"
	}
}
