package musereg

import (
	"context"
	"strings"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	museregister "github.com/chenyme/grok2api/backend/internal/infra/provider/muse/register"
)

// Reconciliation is only a read of the requested binding. Never retry a
// verification, add or deletion, including after an interrupted confirmation.
func (p *sessionPayload) uncertainBinding() bool {
	if p.Reg.ACS == nil || p.ExpectedCredential == nil || p.ErrorCode == "accountscenter_receipt_mismatch" {
		return false
	}
	for i := len(p.Events) - 1; i >= 0; i-- {
		switch p.Events[i].State {
		case "checking_final":
			return true // Even an explicit refusal of the *read* is not a rejected deletion.
		case "removing_original":
			// Older sessions used accountscenter_incomplete for a mismatched
			// mutation ID. Missing receipts go through checking_final.
			return p.Status != "blocked" && p.ErrorCode != "accountscenter_incomplete"
		case "checking_target", "verifying_target":
			return p.Reg.ACS.KeepOld && p.Status != "blocked"
		case "confirming":
			return false
		}
	}
	return false
}

func (s *Service) scheduleBindingCheck(ctx context.Context, session account.AuthSession, p *sessionPayload) (SessionView, error) {
	// A web checkpoint requires the owner, not another background read.
	if p.ErrorCode == "muse_confirm_challenge" || !s.now().Before(session.ExpiresAt) || p.BindingChecks >= 2 {
		p.Status = "failed"
		return s.finishSession(ctx, session, p)
	}
	p.Status = "reconciling"
	saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.saveSession(saveCtx, session, p); err != nil {
		return SessionView{}, err
	}
	s.stopPolling(session.ID, nil)
	s.trace(session.AdminID, p.RecordID, p.Status, account.MuseRecordUpdate{})
	return s.view(session, p), nil
}

func matchesBinding(emails []museregister.EmailBinding, oldEmail, newEmail string, keep bool) bool {
	var verified, original, retained bool
	for _, e := range emails {
		if strings.EqualFold(e.Email, newEmail) {
			verified = e.Confirmed
		}
		if strings.EqualFold(e.Email, oldEmail) {
			original, retained = true, e.Confirmed
		}
	}
	return verified && original == keep && (!keep || retained)
}

func (s *Service) reconcileBinding(ctx context.Context, session account.AuthSession, p *sessionPayload) (SessionView, error) {
	ctx, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	p.BindingChecks++
	acs := p.Reg.ACS
	if acs == nil || p.ExpectedCredential == nil || !strings.EqualFold(p.RebindOldEmail, acs.OldEmail) ||
		!strings.EqualFold(p.Reg.Email, acs.NewEmail) || acs.NewEmail == "" || strings.EqualFold(acs.NewEmail, acs.OldEmail) {
		return s.failSession(ctx, session, p, "contact_mismatch")
	}
	// A process may have stopped between the database commit and publishing
	// its result. Do not even open the account center if we have a receipt.
	if err := s.restoreAccountCommit(ctx, session.ID, p); err != nil {
		return SessionView{}, err
	}
	if p.Status == "done" {
		return s.finishSession(ctx, session, p)
	}
	c, state, ok := s.boundAccount(ctx, p, acs.OldEmail)
	if !ok {
		return s.failSession(ctx, session, p, "account_state_failed")
	}
	reg := p.Reg
	// A verified receipt needs only the local write. Otherwise rebuild a
	// read-only session from the current account, not an expired OTP session.
	if !p.hasBindingProof() {
		fresh, emails, err := s.readBinding(ctx, c, state, reg)
		if err != nil || !matchesBinding(emails, acs.OldEmail, acs.NewEmail, acs.KeepOld) {
			if err != nil {
				p.failProvider(err, "accountscenter_incomplete")
			} else {
				p.ErrorCode = "contact_mismatch"
				p.Upstream = nil
			}
			return s.scheduleBindingCheck(ctx, session, p)
		}
		reg = fresh
	}
	commit := account.MuseBindingCommit{OldEmail: acs.OldEmail, NewEmail: acs.NewEmail, Owner: p.Reservation, KeepOld: acs.KeepOld, Recovery: true}
	state[rebindReceipt] = session.ID
	if err := s.saveBinding(ctx, c, state, reg, commit); err != nil {
		p.failProvider(err, "account_save_failed")
		return s.scheduleBindingCheck(ctx, session, p)
	}
	p.Events = append(p.Events, sessionEvent{State: "binding_recovered", At: s.now()})
	p.bindingCommitted(acs.OldEmail, acs.NewEmail, acs.KeepOld)
	return s.finishSession(ctx, session, p)
}

func (p *sessionPayload) hasBindingProof() bool {
	for _, e := range p.Events {
		if e.State == "removal_acknowledged" || e.State == "binding_verified" {
			return true
		}
	}
	return false
}
