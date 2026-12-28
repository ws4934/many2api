package musereg

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	museregister "github.com/chenyme/grok2api/backend/internal/infra/provider/muse/register"
)

// storedAddress is the login address saved for an account, if any.
func storedAddress(c account.Credential, state map[string]string) string {
	return cmp.Or(strings.TrimSpace(state["bound_email"]), strings.TrimSpace(c.Email))
}

// accountAddress also accepts an address kept only as the account name, as
// left by labelled Cookie imports.
func accountAddress(c account.Credential, state map[string]string) string {
	return cmp.Or(storedAddress(c, state), account.EmailFromName(c.Name))
}

// A local account ID is not an upstream identity. Check the exact account,
// address and credential snapshot before continuing a login or rebind.
func (s *Service) boundAccount(ctx context.Context, p *sessionPayload, email string) (account.Credential, map[string]string, bool) {
	c, state, err := s.accounts.GetCredentialState(ctx, p.AccountID)
	address := storedAddress(c, state)
	if address == "" && p.ExpectedCredential != nil {
		// Nothing is saved to compare with: the task's own address stands
		// while the credentials it started from are unchanged.
		address = email
	}
	ok := err == nil && c.ID == p.AccountID && c.Provider == account.ProviderMuse && state != nil &&
		address != "" && strings.EqualFold(address, email) &&
		(p.ExpectedCredential == nil || *p.ExpectedCredential == snapshotCredential(c))
	return c, state, ok
}

// prepareLoginPersistence prepares the fresh login jar/state for an existing
// upstream account. It never mutates the account store by itself.
func (s *Service) prepareLoginPersistence(p *sessionPayload, result *museregister.RegistrationResult, state map[string]string) (string, bool) {
	if result == nil || strings.TrimSpace(result.HatchSess) == "" {
		return "", false
	}
	encoded, err := json.Marshal(result.Cookies)
	if err != nil {
		return "", false
	}
	rememberLoginRoute(state, p.Reg)
	state["browser"], state["bound_email"] = result.IdentityKey, result.Email
	if result.FrlAccessToken != "" {
		// Never pair fresh access with cookies from another Meta session.
		delete(state, "meta_cookies")
		state["frl_access_token"] = result.FrlAccessToken
		if result.FrlAccountID != "" {
			state["frl_account_id"] = result.FrlAccountID
		}
	}
	if meta := result.MetaCookiesJSON(); meta != "" && meta != "[]" {
		state["meta_cookies"] = meta
	}
	return string(encoded), true
}

// Every entry point uses the same decision before either inserting an account
// or refreshing an existing one. Checking access never implies registration.
func (s *Service) confirmAccess(ctx context.Context, session account.AuthSession, p *sessionPayload, r *museregister.Registrar, cmd sessionCommand) (SessionView, error) {
	login := p.Kind == "login" || p.LoginApproved
	if p.Kind == "login" && !p.LoginApproved && p.AccountID == 0 {
		return s.failSession(ctx, session, p, "account_state_failed")
	}
	var expected account.Credential
	state := map[string]string{}
	if p.AccountID != 0 {
		var ok bool
		expected, state, ok = s.boundAccount(ctx, p, p.Reg.Email)
		if !ok || !login {
			return s.failSession(ctx, session, p, "account_state_failed")
		}
		expectedID := state["frl_account_id"]
		p.Reg.BoundLoginID = &expectedID
	}
	result, err := s.checkAccess(ctx, session, p, r, cmd, login)
	if p.Startup != nil && (result != nil || p.Reg.Existing || len(p.Reg.MetaAccounts) > 0) {
		p.Startup.Sent, p.Startup.DispatchPending = true, false
	}
	// A pending outcome can arrive without a workspace. Do not attribute it
	// to a saved account when the selected Meta identity contradicts it.
	if id := state["frl_account_id"]; id != "" && p.Reg.Existing && p.Reg.FrlAccountID != "" && id != p.Reg.FrlAccountID {
		return s.failSession(ctx, session, p, "identity_mismatch")
	}
	if err != nil {
		if len(p.Reg.MetaAccounts) > 0 || (!login && p.Reg.Existing) {
			return s.awaitDecision(ctx, session, p, err)
		}
		p.resolveAccessError(err, login)
		if login && p.AccountID == 0 && p.Status == "done" && p.RegistrationResult == "age" &&
			p.Reg.Outcome == account.MuseCheckpoint && p.Reg.Checkpoint == "age" && result != nil {
			if encoded, ok := s.prepareLoginPersistence(p, result, state); ok {
				return s.saveNewAccount(ctx, session, p, result, state, encoded)
			}
		}
		return s.finishSession(ctx, session, p)
	}
	if result.Existing != login {
		p.Status, p.ErrorCode = "blocked", "already_registered"
		return s.finishSession(ctx, session, p)
	}
	switch p.Reg.Outcome {
	case account.MuseProduct:
	case account.MuseWaitlist, account.MuseCheckpoint:
		p.Status, p.RegistrationResult = "done", recordResult(p.Reg, false)
		return s.finishSession(ctx, session, p)
	default:
		return s.failSession(ctx, session, p, "muse_access_failed")
	}
	if p.AccountID != 0 && !sameLoginIdentity(expected.UserID, state["frl_account_id"], result) {
		return s.failSession(ctx, session, p, "identity_mismatch")
	}
	encoded, ok := s.prepareLoginPersistence(p, result, state)
	if !ok {
		return s.failSession(ctx, session, p, "account_save_failed")
	}
	if p.AccountID != 0 {
		return s.refreshAccount(ctx, session, p, expected, result, state, encoded)
	}
	return s.saveNewAccount(ctx, session, p, result, state, encoded)
}

func (s *Service) checkAccess(ctx context.Context, session account.AuthSession, p *sessionPayload, r *museregister.Registrar, cmd sessionCommand, login bool) (*museregister.RegistrationResult, error) {
	progress := s.batchProgress(session.AdminID, p.RecordID)
	defer progress.flush()
	p.Reg.Progress = func(step string) {
		if eventLabels[step] != "" {
			p.Events = append(p.Events, sessionEvent{State: step, At: s.now()})
		}
		progress.step(step)
	}
	p.Reg.ProxySIDRotated = func(proxy museregister.TaskProxy, reason string) {
		progress.flush()
		s.trace(session.AdminID, p.RecordID, "proxy_sid_rotated", account.MuseRecordUpdate{
			GroupID: proxy.GroupID, GroupName: proxy.GroupName, Attempted: true, Event: account.MuseRecordEvent{Reason: reason},
		})
	}
	if !login {
		return r.ConfirmAndComplete(ctx, p.Reg, cmd.value, p.Profile, p.InviteCodes, discardProviderLog)
	}

	result, err := cmd.finish(ctx, r, p.Reg)
	// Only an approved login can continue the just-confirmed challenge.
	// Stay in the same exclusive command: no second OTP or UI prompt,
	// and a repeated selection challenge cannot trigger another request.
	var challenge *museregister.RegistrationError
	if cmd.action == submitCode && len(p.Reg.MetaAccounts) == 1 && errors.As(err, &challenge) &&
		challenge.Code == "muse_account_selection_required" {
		p.Reg.Progress("auto_selecting_account")
		return r.SelectAccount(ctx, p.Reg, p.Reg.MetaAccounts[0].ID)
	}
	return result, err
}

// An OTP can reveal an existing account or a choice of identities. Persist
// either challenge even if the caller disconnects after submitting the code.
func (s *Service) awaitDecision(ctx context.Context, session account.AuthSession, p *sessionPayload, cause error) (SessionView, error) {
	p.awaitLogin()
	if len(p.Reg.MetaAccounts) > 0 {
		p.Status = "awaiting_account_selection"
		p.Baseline = nil
		p.ManualFallback = false
		p.Upstream = classifyProviderFailure(cause, "muse_account_selection_required").upstream
	}
	saveCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer stop()
	if err := s.saveSession(saveCtx, session, p); err != nil {
		return SessionView{}, err
	}
	s.trace(session.AdminID, p.RecordID, p.Status, account.MuseRecordUpdate{LoginOnly: true})
	s.stopPolling(session.ID, nil)
	return s.view(session, p), nil
}

// Product access is not credential health. Only persist a decision from the
// verified login, never an OTP challenge, a failed request or a rebind.
func (p *sessionPayload) accessDecision() *account.MuseAccessDecision {
	expected := p.ExpectedCredential
	if expected == nil || p.AccountID == 0 || p.Reg == nil || p.Result != nil ||
		!(p.Kind == "login" || (p.Kind == "register" && p.LoginApproved)) {
		return nil
	}
	pending := p.Status == "done" && (p.Reg.Outcome == account.MuseWaitlist || p.Reg.Outcome == account.MuseCheckpoint)
	denied := p.Status == "blocked" && p.ErrorCode == "geo_blocked"
	if !pending && !denied {
		return nil
	}
	return &account.MuseAccessDecision{
		Expected: account.Credential{ID: p.AccountID, Email: p.Reg.Email, EncryptedState: expected.State,
			EncryptedAccessToken: expected.Primary, EncryptedRefreshToken: expected.Refresh},
		Result: p.RegistrationResult,
	}
}
