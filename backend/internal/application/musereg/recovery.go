package musereg

import (
	"context"
	"errors"
	"strings"
	"time"

	accountapp "github.com/chenyme/grok2api/backend/internal/application/account"
	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/domain/emailpool"
	"github.com/chenyme/grok2api/backend/internal/repository"
)

type taskQueue interface {
	Due(context.Context, time.Time, []string) ([]account.AuthSession, error)
}

// Called with s.mu held. Standalone service tests have no application loop.
func (s *Service) workerContext() context.Context {
	if s.background != nil {
		return s.background
	}
	return context.Background()
}

func (s *Service) Run(ctx context.Context) {
	s.mu.Lock()
	s.background = ctx
	s.mu.Unlock()
	// A previous worker may have persisted a definitive login response
	// before settling the mailbox. Only reconcile its own finished task.
	if store, ok := s.sessions.(recordStore); ok {
		if err := store.ReconcileLoginCheckpoints(ctx, s.isWebCheckpointReceipt); err != nil && ctx.Err() == nil {
			s.logger.Error("muse_login_checkpoint_reconciliation_failed")
		}
		if err := store.ReconcileUnregisteredGmail(ctx); err != nil && ctx.Err() == nil {
			s.logger.Error("muse_gmail_reconciliation_failed")
		}
	}
	go s.recoverLogins(ctx)
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		if err := s.recoverTasks(ctx); err != nil && ctx.Err() == nil {
			s.logger.Error("muse_task_recovery_failed")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Service) isWebCheckpointReceipt(sealed string) bool {
	reply := s.openUpstream(sealed)
	if reply == nil || reply.Status != 403 || reply.Source != "POST /api/hatch/accept-tos" {
		return false
	}
	return reply.RequiresWebCheckpoint()
}

func (s *Service) recoverTasks(ctx context.Context) error {
	now := s.now()
	// Recover evidence and settle the exact original lease before generic
	// expiration can turn a committed outcome into a timeout.
	expiryErr := s.finalizeExpired(ctx, now)
	if expiryErr == nil {
		if err := s.pool.ExpireReservations(ctx, now); err != nil {
			return err
		}
		if store, ok := s.sessions.(recordStore); ok {
			expiryErr = store.ExpireRecords(ctx, now)
		}
	}
	queue, ok := s.sessions.(taskQueue)
	if !ok {
		return expiryErr
	}
	s.mu.Lock()
	running := make([]string, 0, len(s.cancels)+len(s.batchCancels))
	for id := range s.cancels {
		running = append(running, id)
	}
	for id := range s.batchCancels {
		running = append(running, id)
	}
	s.mu.Unlock()
	due, err := queue.Due(ctx, now, running)
	if err != nil {
		return err
	}
	for _, row := range due {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if row.Kind == batchKind {
			s.runBatch(row.ID, row.AdminID)
			continue
		}
		session, p, err := s.loadSession(ctx, row.ID, row.AdminID)
		if err != nil {
			continue
		}
		switch p.Status {
		case "starting", "sending_otp":
			// A restart may have interrupted a dispatch. Never replay it.
			if now.Sub(p.CreatedAt) >= registrationStartBudget {
				if err := s.finishInterrupted(ctx, session, p); err != nil {
					s.logger.Error("muse_start_recovery_failed")
				}
			}
		case "reconciling":
			// Due holds a one-minute lease; the read has a shorter deadline.
			go func() {
				if _, err := s.reconcileBinding(ctx, session, p); err != nil && ctx.Err() == nil {
					s.logger.Error("muse_binding_recovery_failed", "task_id", session.ID)
				}
			}()
		case "auto_waiting":
			s.resumeMailbox(ctx, session, p)
		case "rebind_pending":
			go s.continueRebind(row.ID, row.AdminID)
		case "rebind_starting":
			// Never repeat a contact mutation. A committed child can be reattached.
			if child, err := s.Get(ctx, p.NextSessionID, row.AdminID); err == nil && child.Kind == "rebind" && child.AccountID == p.AccountID {
				p.Status, p.Result = "done", p.Registered
				_, _ = s.finishSession(ctx, session, p)
			} else if s.now().Sub(p.UpdatedAt) > 3*time.Minute {
				p.Status, p.ErrorCode = "failed", "followup_failed"
				_, _ = s.finishSession(ctx, session, p)
			}
		case "confirming", "resending":
			if now.Sub(p.UpdatedAt) > 5*time.Minute {
				if err := s.finishInterrupted(ctx, session, p); err != nil {
					s.logger.Error("muse_interrupted_recovery_failed")
				}
			}
		}
	}
	return expiryErr
}

// An account transaction may have committed after the last session checkpoint.
// Reconstruct its public summary without repeating any external operation.
func (s *Service) finishInterrupted(ctx context.Context, session account.AuthSession, p *sessionPayload) error {
	wasConfirming := p.Status == "confirming" || p.Status == "reconciling"
	previous := p.Status
	p.Status, p.ErrorCode = "failed", "interrupted"
	if !s.now().Before(session.ExpiresAt) && !wasConfirming {
		p.ErrorCode = "session_expired"
	}
	if previous == "rebind_starting" && p.Registered != nil {
		if child, err := s.Get(ctx, p.NextSessionID, session.AdminID); err == nil && child.Kind == "rebind" && child.AccountID == p.AccountID {
			p.Status, p.ErrorCode, p.Result = "done", "", p.Registered
			_, err = s.finishSession(ctx, session, p)
			return err
		}
	}
	if wasConfirming && p.AccountID != 0 && (p.Kind == "rebind" || (p.Kind == "login" && !p.LoginApproved)) {
		if err := s.restoreAccountCommit(ctx, session.ID, p); err != nil {
			return err
		}
		if p.Kind == "rebind" && p.Status != "done" && p.ExpectedCredential != nil && p.Reg.ACS != nil {
			_, err := s.reconcileBinding(ctx, session, p)
			return err
		}
	}
	if store, ok := s.sessions.(recordStore); ok && p.trackedAccess() && p.RecordID != "" {
		row, err := store.GetRecord(ctx, session.AdminID, p.RecordID)
		if err != nil && !errors.Is(err, repository.ErrNotFound) {
			return err
		}
		if row.AccountID != 0 && row.Result == "success" {
			p.AccountID, p.RegistrationResult, p.Reservation = row.AccountID, row.Result, ""
			result := &ResultView{Existing: row.LoginOnly || p.LoginApproved, AccountID: row.AccountID, AccountCreated: p.ExpectedCredential == nil, Email: p.Reg.Email}
			if p.FollowUp != nil && !result.Existing {
				p.Registered, p.ErrorCode = result, "followup_failed"
			} else {
				p.Upstream = s.openUpstream(row.EncryptedUpstream)
				p.Result, p.Status, p.ErrorCode = result, "done", ""
			}
		}
	}
	_, err := s.finishSession(ctx, session, p)
	return err
}

const (
	loginReceipt  = "muse_last_login_task"
	rebindReceipt = "muse_last_rebind_task"
)

// The task ID and binding must both match. A changed credential alone
// could have come from a different task or an automatic token refresh.
func (s *Service) restoreAccountCommit(ctx context.Context, id string, p *sessionPayload) error {
	c, state, err := s.accounts.GetCredentialState(ctx, p.AccountID)
	if errors.Is(err, accountapp.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if c.Provider != account.ProviderMuse || c.ID != p.AccountID || c.Email == "" || !strings.EqualFold(c.Email, state["bound_email"]) {
		return nil
	}
	switch p.Kind {
	case "login":
		if state[loginReceipt] == id && strings.EqualFold(c.Email, p.Reg.Email) {
			p.Status, p.ErrorCode, p.RegistrationResult = "done", "", "success"
			p.Result = &ResultView{Existing: true, AccountID: c.ID, Email: c.Email, VMID: c.UserID, FrlAccountID: state["frl_account_id"]}
		}
	case "rebind":
		acs := p.Reg.ACS
		if acs != nil && state[rebindReceipt] == id && strings.EqualFold(c.Email, acs.NewEmail) && strings.EqualFold(acs.OldEmail, p.RebindOldEmail) {
			p.bindingCommitted(acs.OldEmail, acs.NewEmail, acs.KeepOld)
		}
	}
	return nil
}

func (s *Service) resumeMailbox(ctx context.Context, session account.AuthSession, p *sessionPayload) {
	remaining := p.Deadline.Sub(s.now())
	cfg, registrar := s.snapshot()
	credential := ""
	if p.EmailProvider == emailpool.KindGmail {
		entry, err := s.pool.GetPoolEntry(ctx, p.PoolID)
		if err != nil {
			return
		}
		if entry.Email != p.Reg.Email || entry.UsedFor != p.Reservation || entry.State(s.now()) != emailpool.Reserved {
			s.endPolling(session.ID, session.AdminID, p.revision, "pool_conflict")
			return
		}
		credential, err = s.mailboxCredential(entry, cfg)
		if err != nil {
			s.endPolling(session.ID, session.AdminID, p.revision, "mailbox_unavailable")
			return
		}
	}
	if remaining <= 0 {
		s.endPolling(session.ID, session.AdminID, p.revision, "otp_timeout")
		return
	}
	mail := s.providerConfig(cfg, p.EmailProvider, credential)
	mail.DialContext = registrar.MailboxDialer(p.Reg)
	prov, err := s.newMailbox(mail)
	if err != nil {
		s.endPolling(session.ID, session.AdminID, p.revision, "mailbox_unavailable")
		return
	}
	// Preparation may race cancellation, another recovery, or a resend.
	unlock := s.sessionLock(session.ID)
	defer unlock()
	s.mu.Lock()
	running := s.cancels[session.ID] != nil
	s.mu.Unlock()
	if running {
		_ = prov.Close()
		return
	}
	_, latest, err := s.loadSession(ctx, session.ID, session.AdminID)
	if err != nil || latest.Status != "auto_waiting" || latest.revision != p.revision {
		_ = prov.Close()
		return
	}
	s.progress(session.AdminID, p.RecordID)("resumed")
	s.activateSession(session, p, prov)
}

func (s *Service) continueRebind(id string, adminID uint64) {
	s.mu.Lock()
	ctx, cancel := context.WithTimeout(s.workerContext(), 2*time.Minute)
	s.mu.Unlock()
	defer cancel()
	session, p, err := s.loadSession(ctx, id, adminID)
	if err != nil || p.Status != "rebind_pending" || p.FollowUp == nil || p.Registered == nil {
		return
	}
	// Old checkpoints may have scheduled a follow-up for an unconfirmed account.
	if !p.AccessVerified || p.RegistrationResult != "success" {
		p.Status, p.ErrorCode = "failed", "followup_unverified"
		_, _ = s.finishSession(ctx, session, p)
		return
	}
	if !p.Registered.AccountCreated || p.Registered.Existing || p.AccountID == 0 || p.AccountID != p.FollowUp.AccountID || p.Reg.TaskProxy == nil || p.NextSessionID == "" {
		p.Status, p.ErrorCode = "failed", "followup_failed"
		_, _ = s.finishSession(ctx, session, p)
		return
	}
	p.Status = "rebind_starting"
	if err := s.saveSession(ctx, session, p); err != nil {
		return
	}
	p.FollowUp.recordID = id
	p.FollowUp.registrationAffinity = p.Reg.EgressAffinity
	intent := startIntent{kind: "followup", id: p.NextSessionID, accountID: p.AccountID, params: p.FollowUp}
	_, err = s.startSingle(ctx, adminID, intent, func(childID string) (SessionView, error) {
		return s.startRebind(ctx, adminID, *p.FollowUp, childID, p.Reg.TaskProxy)
	})
	if err != nil {
		p.failProvider(err, "followup_failed")
	} else {
		p.Status, p.Result = "done", p.Registered
	}
	if _, err := s.finishSession(ctx, session, p); err != nil {
		s.logger.Error("muse_followup_checkpoint_failed")
	}
}

func (s *Service) Recent(ctx context.Context, adminID uint64) ([]account.MuseTaskRef, error) {
	if adminID == 0 {
		return nil, ErrSessionForbidden
	}
	store, ok := s.sessions.(interface {
		Recent(context.Context, uint64, time.Time) ([]account.MuseTaskRef, error)
	})
	if !ok {
		return []account.MuseTaskRef{}, nil
	}
	return store.Recent(ctx, adminID, s.now())
}
