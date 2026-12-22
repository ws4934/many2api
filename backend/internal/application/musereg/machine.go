package musereg

import (
	"slices"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
)

// Each phase owns two kinds of exits: commands taken before an external
// effect, and results produced by a worker. Only commands appear in the UI.
type phase struct {
	commands []commandEdge
	results  []string
	final    bool
}

type commandEdge struct{ action, target string }

const (
	submitCode    = "submit_otp"
	resendCode    = "resend"
	approveLogin  = "approve_login"
	selectAccount = "select_account"
	cancelTask    = "cancel"
)

var (
	cancelEdge = commandEdge{cancelTask, "cancelled"}
	codeEdges  = []commandEdge{{submitCode, "confirming"}, {resendCode, "resending"}, cancelEdge}
	phases     = map[string]phase{
		"starting":                   {commands: []commandEdge{cancelEdge}, results: []string{"sending_otp", "failed", "blocked"}},
		"sending_otp":                {results: []string{"awaiting_otp", "auto_waiting", "awaiting_login", "failed", "blocked"}},
		"awaiting_login":             {commands: []commandEdge{{approveLogin, ""}, cancelEdge}},
		"awaiting_account_selection": {commands: []commandEdge{{selectAccount, "confirming"}, cancelEdge}},
		"auto_waiting":               {commands: codeEdges, results: []string{"awaiting_otp", "failed"}},
		"awaiting_otp":               {commands: codeEdges},
		"resending":                  {results: []string{"auto_waiting", "awaiting_otp", "awaiting_login", "failed", "blocked"}},
		"confirming":                 {results: []string{"awaiting_login", "awaiting_account_selection", "rebind_pending", "reconciling", "done", "blocked", "failed"}},
		"reconciling":                {results: []string{"done", "failed"}},
		"rebind_pending":             {commands: []commandEdge{cancelEdge}, results: []string{"rebind_starting", "failed"}},
		"rebind_starting":            {results: []string{"done", "failed"}},
		"done":                       {final: true},
		"blocked":                    {final: true},
		"failed":                     {final: true},
		"cancelled":                  {final: true},
	}
)

func terminal(status string) bool { return phases[status].final }

// Consent after a verified OTP continues the same session; earlier consent
// only opens the appropriate prompt. Neither branch sends a second code.
func (e commandEdge) destination(p *sessionPayload) string {
	switch e.action {
	case approveLogin:
		if p.Kind != "register" || p.Reg == nil {
			return ""
		}
		if p.Reg.Existing {
			return "confirming"
		}
		if p.ManualFallback || p.EmailProvider == "manual" {
			return "awaiting_otp"
		}
		return "auto_waiting"
	case selectAccount:
		if (p.Kind != "register" && p.Kind != "login") || p.Reg == nil || len(p.Reg.MetaAccounts) == 0 {
			return ""
		}
	case submitCode:
		if p.Kind != "login" && p.Kind != "register" && p.Kind != "rebind" {
			return ""
		}
	case resendCode:
		if p.Kind != "register" && p.Kind != "login" {
			return ""
		}
	}
	return e.target
}

func (p *sessionPayload) commandTarget(action string) string {
	if action == approveLogin && p.LoginApproved {
		return ""
	}
	for _, edge := range phases[p.Status].commands {
		if edge.action == action {
			return edge.destination(p)
		}
	}
	return ""
}

func (p *sessionPayload) actions() []string {
	commands := phases[p.Status].commands
	actions := make([]string, 0, len(commands))
	for _, edge := range commands {
		if p.commandTarget(edge.action) != "" {
			actions = append(actions, edge.action)
		}
	}
	return actions
}

// The persisted phase and revision are the last successful checkpoint.
// Recheck every write, including internal work and restart recovery.
func (p *sessionPayload) validTransition() bool {
	from, ok := phases[p.persistedStatus]
	if !ok || from.final || p.Status == "" {
		return false
	}
	// An in-phase write only records progress.
	if p.persistedStatus == p.Status {
		return true
	}
	for _, edge := range from.commands {
		if edge.destination(p) == p.Status {
			return edge.action != approveLogin || p.LoginApproved
		}
	}
	if !slices.Contains(from.results, p.Status) {
		return false
	}
	switch p.Status {
	case "reconciling":
		return p.Kind == "rebind" && p.Reg != nil && p.Reg.ACS != nil
	case "awaiting_login", "rebind_pending", "rebind_starting":
		return p.Kind == "register" && !p.LoginApproved
	case "awaiting_account_selection":
		return p.commandTarget(selectAccount) != ""
	}
	return true
}

// Execution phase and business result are separate: an unresolved challenge
// stops authentication but belongs in verification, not transport failures.
func failureDecision(code string) (phase, result string) {
	switch code {
	case "muse_confirm_challenge":
		return "blocked", "checkpoint"
	case "registration_blocked", "muse_request_blocked", "muse_dispatch_rejected", "geo_blocked", "accountscenter_rejected", "accountscenter_delete_failed", "accountscenter_verify_failed", "accountscenter_add_failed", "already_registered", "muse_account_selection_required":
		return "blocked", "blocked"
	default:
		return "failed", "failed"
	}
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
		}
	}
}
