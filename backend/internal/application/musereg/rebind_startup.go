package musereg

import (
	"context"
	"errors"
	"strings"
	"time"

	accountdomain "github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/domain/emailpool"
	"github.com/chenyme/grok2api/backend/internal/infra/emailprovider"
	museregister "github.com/chenyme/grok2api/backend/internal/infra/provider/muse/register"
	"github.com/chenyme/grok2api/backend/internal/repository"
)

// Reuse the validated route, account and settings snapshot for both start
// modes. Network resources are owned exclusively by the dispatch worker.
type rebindStart struct {
	session          accountdomain.AuthSession
	payload          *sessionPayload
	cfg              Config
	registrar        *museregister.Registrar
	reg              *museregister.RegistrationState
	inbox            emailprovider.Provider
	expected         credentialSnapshot
	country, mailbox string
	async, keepOld   bool
}

func (s *Service) queueRebind(ctx context.Context, plan *rebindStart) (SessionView, error) {
	session, p := plan.session, plan.payload
	if err := s.createSession(ctx, session, p); err != nil {
		_ = plan.inbox.Close()
		return SessionView{}, err
	}
	view := s.view(session, p)
	s.mu.Lock()
	work, cancel := context.WithTimeout(s.workerContext(), min(registrationStartBudget, plan.cfg.SessionTTL))
	s.active[session.ID] = struct{}{}
	s.cancels[session.ID] = cancel
	s.mu.Unlock()
	go func() {
		defer cancel()
		_, err := s.dispatchRebind(work, plan)
		if err == nil {
			return
		}
		unlock := s.sessionLock(session.ID)
		defer unlock()
		if work.Err() == context.Canceled {
			s.cleanupSessionRuntime(session.ID)
			return
		}
		// dispatchRebind has already settled any reserved target on failure.
		p.Reservation = ""
		p.failProvider(err, "muse_rebind_failed")
		if _, err := s.finishSession(work, session, p); err != nil {
			s.logger.Error("muse_rebind_checkpoint_failed", "task_id", session.ID)
		}
	}()
	return view, nil
}

func (s *Service) dispatchRebind(ctx context.Context, plan *rebindStart) (SessionView, error) {
	session, payload := plan.session, plan.payload
	sessionID, adminID := session.ID, session.AdminID
	cfg, registrar, reg, emailProv := plan.cfg, plan.registrar, plan.reg, plan.inbox
	oldEmail, newEmailIn := payload.RebindOldEmail, payload.Reg.Email
	started := false
	defer func() {
		if !started {
			_ = emailProv.Close()
		}
	}()
	invalid := func(code string) error {
		if plan.async || payload.RecordID != "" {
			return &StartFailure{code: code}
		}
		return InputError(errorMessages[code])
	}
	progress := s.batchProgress(adminID, payload.RecordID)
	reg.Progress = progress.step
	failStart := func(err error) error {
		failure := classifyProviderFailure(err, "muse_rebind_failed")
		s.logger.Warn("muse_rebind_start_failed", "task_id", sessionID, "error_code", failure.code, "reason", failure.Error(), "phases", failure.phases)
		return failure
	}
	// A registration follow-up is already on the verified parent route.
	if payload.RecordID == "" && reg.HasProxy() {
		payload.Startup = &StartupTiming{StartedAt: s.now().UnixMilli(), ProxyCheck: true}
		err := registrar.CheckAccountProxy(ctx, reg, func(e museregister.ProxyCheckEvent) error {
			now := s.now()
			code := ""
			if e.Cause != nil {
				code = classifyStartFailure(e.Cause, false).code
			}
			payload.markProxyCheck(e, code, now)
			if e.Step != "proxy_check" {
				payload.Startup.FinishedAt = now.UnixMilli()
			}
			if !plan.async {
				return nil
			}
			unlock := s.sessionLock(sessionID)
			defer unlock()
			return s.saveSession(ctx, session, payload)
		})
		if err != nil {
			return SessionView{}, failStart(err)
		}
	}
	// Generating an address can consume an external mailbox. Verify the
	// source first. For an explicit address, check availability and inbox
	// access before making any Accounts Center request.
	var err error
	var ready *museregister.RebindPreparation
	if newEmailIn == "" {
		ready, err = registrar.PrepareRebind(ctx, reg, oldEmail, discardProviderLog)
		progress.flush()
		if err != nil {
			return SessionView{}, failStart(err)
		}
	}
	if err := ctx.Err(); err != nil {
		return SessionView{}, err
	}
	prepared, err := emailProv.Prepare(ctx, newEmailIn, plan.mailbox, "rebind:"+sessionID)
	if err != nil {
		if errors.Is(err, emailprovider.ErrDomainUnavailable) {
			return SessionView{}, invalid("rebind_domain_unavailable")
		}
		if errors.Is(err, emailprovider.ErrNoActiveDomains) {
			return SessionView{}, invalid("rebind_no_domains")
		}
		if payload.EmailProvider == "omnimail" && newEmailIn == "" {
			return SessionView{}, invalid("rebind_create_mailbox")
		}
		return SessionView{}, &StartFailure{code: "rebind_prepare_mailbox"}
	}
	owner := ""
	if s.pool != nil {
		owner = "rebind:" + sessionID
		if !emailProv.SupportsAutoOTP() {
			reserved, err := s.pool.ReserveIfPooled(ctx, prepared.Email, owner)
			if err != nil {
				if errors.Is(err, repository.ErrConflict) {
					return SessionView{}, invalid("rebind_target_occupied")
				}
				return SessionView{}, &StartFailure{code: "muse_reservation_failed"}
			}
			if !reserved {
				owner = ""
			}
		}
	}
	defer func() {
		if started || owner == "" {
			return
		}
		if reg.OTPSendAttempted {
			_ = s.settle(owner, emailpool.Review, 0, "delivery_uncertain")
		} else {
			_ = s.settle(owner, emailpool.Available, 0, "")
		}
	}()
	if strings.EqualFold(prepared.Email, oldEmail) {
		return SessionView{}, invalid("rebind_same_email")
	}
	var baseline map[string]struct{}
	var since time.Time
	if emailProv.SupportsAutoOTP() {
		since = time.Now().Add(-5 * time.Second)
		baseline, err = emailProv.Baseline(ctx, prepared.Email, prepared.Mailbox)
		if err != nil {
			return SessionView{}, &StartFailure{code: "rebind_read_mailbox"}
		}
	}
	if payload.RecordID != "" {
		target, err := s.cipher.Encrypt(prepared.Email)
		if err != nil {
			return SessionView{}, err
		}
		s.trace(adminID, payload.RecordID, "target_ready", accountdomain.MuseRecordUpdate{EncryptedTarget: target})
	}
	reg.Mailbox = prepared.Mailbox
	reg.Email = prepared.Email
	reg.EmailProvider = emailProv.Name()
	payload.Baseline, payload.Since = baseline, since
	payload.Reg.Email = prepared.Email
	if owner != "" {
		if err := s.pool.ProtectReservation(ctx, owner, s.now().Add(cfg.SessionTTL+preflightTTLBuffer)); err != nil {
			return SessionView{}, &StartFailure{code: "muse_reservation_failed"}
		}
	}
	if ready == nil {
		ready, err = registrar.PrepareRebind(ctx, reg, oldEmail, discardProviderLog)
		progress.flush()
		if err != nil {
			return SessionView{}, failStart(err)
		}
	}
	if plan.async {
		// Recheck the account after slow preparation. A cancelled or stale
		// task must lose the revision check before any contact mutation.
		current, _, readErr := s.accounts.GetCredentialState(ctx, payload.AccountID)
		if readErr != nil || snapshotCredential(current) != plan.expected {
			return SessionView{}, &StartFailure{code: "account_state_failed"}
		}
		payload.Status = "sending_otp"
		payload.Reservation = owner
		unlock := s.sessionLock(sessionID)
		err = s.saveSession(ctx, session, payload)
		unlock()
		if err != nil {
			return SessionView{}, err
		}
	}
	err = ready.Send(ctx, prepared.Email, plan.country)
	progress.flush()
	if err != nil {
		return SessionView{}, failStart(err)
	}
	reg.ACS.KeepOld = plan.keepOld
	payload.Reg = reg
	payload.Reservation = owner
	payload.ExpectedCredential = &plan.expected
	payload.waitForOTP(emailProv.SupportsAutoOTP())
	now := s.now()
	if !plan.async {
		session.NextPollAt = now.Add(2 * time.Second)
		session.ExpiresAt = now.Add(cfg.SessionTTL).Truncate(time.Microsecond)
		payload.CreatedAt = now
	}
	payload.Deadline = now.Add(min(cfg.OTPTimeout, session.ExpiresAt.Sub(now)))
	unlock := s.sessionLock(sessionID)
	defer unlock()
	if plan.async {
		saveCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer stop()
		err = s.saveSession(saveCtx, session, payload)
	} else {
		err = s.createSession(ctx, session, payload)
	}
	if err != nil {
		return SessionView{}, err
	}
	started = true
	s.trace(adminID, payload.RecordID, "rebind_waiting", accountdomain.MuseRecordUpdate{ExpiresAt: session.ExpiresAt})
	s.activateSession(session, payload, emailProv)
	return s.view(session, payload), nil
}
