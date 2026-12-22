package musereg

import (
	"cmp"
	"context"
	"errors"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/infra/emailprovider"
	museregister "github.com/chenyme/grok2api/backend/internal/infra/provider/muse/register"
)

// Millisecond timestamps share a clock. Proxy preflight gates inbox access;
// the send barrier waits for both the mailbox baseline and auth.
type StartupTiming struct {
	DispatchPending bool               `json:"dispatchPending,omitempty"`
	Sent            bool               `json:"sent"`
	ObservedAt      int64              `json:"observedAt,omitempty"`
	StartedAt       int64              `json:"startedAt"`
	ProxyCheck      bool               `json:"proxyCheck,omitempty"`
	ProxyChecks     []ProxyCheckTiming `json:"proxyChecks,omitempty"`
	HomeRetryAt     int64              `json:"homeRetryAt,omitempty"`
	HomeRetryReason string             `json:"homeRetryReason,omitempty"`
	SIDChanged      bool               `json:"sidChanged,omitempty"`
	InboxReadyAt    int64              `json:"inboxReadyAt,omitempty"`
	HomeAt          int64              `json:"homeAt,omitempty"`
	AuthReadyAt     int64              `json:"authReadyAt,omitempty"`
	SendingAt       int64              `json:"sendingAt,omitempty"`
	FinishedAt      int64              `json:"finishedAt,omitempty"`
}

// Each check includes the exit lookup but excludes the Muse home GET.
// Store the library label, never the rendered username or SID.
type ProxyCheckTiming struct {
	ExitIP     string `json:"exitIp,omitempty"`
	Country    string `json:"country,omitempty"`
	Name       string `json:"name,omitempty"`
	StartedAt  int64  `json:"startedAt"`
	FinishedAt int64  `json:"finishedAt,omitempty"`
	SIDChanged bool   `json:"sidChanged,omitempty"`
	ErrorCode  string `json:"errorCode,omitempty"`
}

type startPlan struct {
	cfg                      Config
	registrar                *museregister.Registrar
	backups                  []museregister.TaskProxy
	inbox                    emailprovider.Provider
	mode, taskType           string
	login, releaseBeforeSend bool
}

func (s *Service) queueStartup(ctx context.Context, admin uint64, p *sessionPayload, plan startPlan) (SessionView, error) {
	now := s.now()
	reg := p.Reg
	session := account.AuthSession{ID: reg.ID, Kind: sessionKind, TaskType: plan.taskType, AdminID: admin, Provider: account.ProviderMuse,
		Interval: 2 * time.Second, NextPollAt: now.Add(2 * time.Second), ExpiresAt: now.Add(plan.cfg.SessionTTL).Truncate(time.Microsecond)}
	// Only the worker owns the mutable HTTP state while the inbox and
	// authentication requests run. The checkpoint needs no cookies yet.
	p.Reg = &museregister.RegistrationState{ID: reg.ID, Email: reg.Email}
	p.Startup = &StartupTiming{StartedAt: now.UnixMilli(), ProxyCheck: reg.HasProxy()}
	p.ReleaseBeforeSend = plan.releaseBeforeSend
	if plan.inbox != nil {
		p.EmailProvider = plan.inbox.Name()
	}
	if err := s.createSession(ctx, session, p); err != nil {
		if plan.inbox != nil {
			_ = plan.inbox.Close()
		}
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
		if err := s.runStartup(work, session, p, reg, plan); err != nil && !errors.Is(err, context.Canceled) {
			s.logger.Error("muse_start_checkpoint_failed", "task_id", session.ID)
			s.cleanupSessionRuntime(session.ID)
		}
	}()
	return view, nil
}

func (s *Service) runStartup(ctx context.Context, session account.AuthSession, p *sessionPayload, reg *museregister.RegistrationState, plan startPlan) error {
	id, admin, record := session.ID, session.AdminID, p.RecordID
	inbox := plan.inbox
	defer func() {
		if inbox != nil {
			_ = inbox.Close()
		}
	}()
	var baseline map[string]struct{}
	var savedCount int
	mailbox := reg.Mailbox
	email := reg.Email
	group, prep := errgroup.WithContext(ctx)
	// Serialize only short checkpoint writes, never the network waits.
	mark := func(step string) error {
		unlock := s.sessionLock(id)
		defer unlock()
		if err := prep.Err(); err != nil {
			return err
		}
		now := s.now().UnixMilli()
		switch step {
		case "inbox_ready":
			p.Startup.InboxReadyAt = now
		case "home_retry", "home_sid_retry", "home_eof_sid_retry":
			p.Startup.HomeRetryAt = now
			p.Startup.SIDChanged = p.Startup.SIDChanged || step != "home_retry"
			p.Startup.HomeRetryReason = "timeout"
			if step == "home_eof_sid_retry" {
				p.Startup.HomeRetryReason = "eof"
			}
			p.Events = append(p.Events, sessionEvent{State: step, At: s.now()})
		case "home":
			p.Startup.HomeAt = now
		case "auth_ready":
			p.Startup.AuthReadyAt = now
		}
		s.progress(admin, record)(step)
		return s.saveSession(prep, session, p)
	}
	prepareInbox := func() error {
		if inbox == nil {
			provider, err := s.loginProvider(prep, plan.cfg, plan.mode, email, plan.registrar, reg)
			if err != nil {
				return &StartFailure{code: "mailbox_unavailable"}
			}
			inbox = provider
		}
		if mailbox == "" {
			mailbox = email
			if inbox.Name() == "icloud" {
				mailbox = plan.cfg.ICloudForward
			}
		}
		if inbox.SupportsAutoOTP() {
			var err error
			baseline, err = inbox.Baseline(prep, email, mailbox)
			if err != nil {
				if prep.Err() != nil {
					return prep.Err()
				}
				if plan.mode == "auto" {
					_ = inbox.Close()
					inbox, baseline = &emailprovider.ManualProvider{}, nil
				} else if errors.Is(err, emailprovider.ErrAuthorization) {
					return &StartFailure{code: "authorization_failed"}
				} else {
					return &StartFailure{code: "mailbox_unavailable"}
				}
			}
		}
		return mark("inbox_ready")
	}
	var checkpointErr error
	reg.Progress = func(step string) {
		if checkpointErr == nil {
			checkpointErr = mark(step)
		}
	}
	switched := func(from, to museregister.TaskProxy, cause error) {
		failure := classifyStartFailure(cause, false)
		s.trace(admin, record, "proxy_rotated", account.MuseRecordUpdate{GroupID: to.GroupID, GroupName: to.GroupName, Event: account.MuseRecordEvent{FromProxy: from.GroupName, ToProxy: to.GroupName, Reason: failure.code, Phases: failure.phases}})
	}
	var preflightErr error
	if p.Startup.ProxyCheck {
		reg.ProxyCheck = func(e museregister.ProxyCheckEvent) error {
			unlock := s.sessionLock(id)
			defer unlock()
			if err := prep.Err(); err != nil {
				return err
			}
			now := s.now()
			code := s.traceProxyCheck(admin, record, e)
			p.markProxyCheck(e, code, now)
			return s.saveSession(prep, session, p)
		}
		preflightErr = plan.registrar.PreflightHome(prep, reg, plan.backups, switched)
		reg.ProxyCheck = nil
	} else {
		s.progress(admin, record)("connecting")
	}
	if preflightErr == nil && checkpointErr == nil {
		group.Go(prepareInbox)
		group.Go(func() error {
			var err error
			if plan.login {
				savedCount, err = plan.registrar.PrepareLogin(prep, reg, email, discardProviderLog)
			} else {
				savedCount, err = plan.registrar.PrepareRegistration(prep, reg, email, discardProviderLog, plan.backups, switched)
			}
			return cmp.Or(err, checkpointErr)
		})
	}
	workerErr := group.Wait()
	err := cmp.Or(preflightErr, workerErr, checkpointErr)
	reg.Progress = nil
	if ctx.Err() == context.Canceled {
		return ctx.Err()
	}
	if err == nil {
		err = ctx.Err()
	}
	p.Reg = reg
	var dispatch *museregister.RegisterStartResult
	if err == nil {
		p.EmailProvider = inbox.Name()
		reg.EmailProvider, reg.Mailbox = p.EmailProvider, mailbox
		p.Baseline = baseline
		// A durable version check wins against a concurrent cancel, including
		// from another server. Nothing may send before this write succeeds.
		p.Status = "sending_otp"
		p.Startup.SendingAt = s.now().UnixMilli()
		p.Since = s.now().Add(-5 * time.Second)
		unlock := s.sessionLock(id)
		err = s.saveSession(ctx, session, p)
		unlock()
		if err != nil {
			return err
		}
		dispatch, err = plan.registrar.SendOTP(ctx, reg, savedCount, discardProviderLog)
	}
	unlock := s.sessionLock(id)
	defer unlock()
	if ctx.Err() == context.Canceled {
		return ctx.Err()
	}
	p.Startup.FinishedAt = s.now().UnixMilli()
	if err != nil {
		cause := classifyStartFailure(err, reg.OTPSendAttempted)
		p.failProvider(cause, "start_failed")
		_, saveErr := s.finishSession(ctx, session, p)
		return saveErr
	}
	p.Startup.DispatchPending = dispatch.DispatchPending
	p.Startup.Sent = !dispatch.DispatchPending
	s.progress(admin, record)(dispatch.DispatchStep())
	p.waitForOTP(inbox.SupportsAutoOTP())
	now := s.now()
	p.Deadline = now.Add(min(plan.cfg.OTPTimeout, session.ExpiresAt.Sub(now)))
	saveCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer stop()
	if err := s.saveSession(saveCtx, session, p); err != nil {
		return err
	}
	step := "waiting"
	if p.Status == "awaiting_login" {
		step = p.Status
	}
	s.trace(admin, record, step, account.MuseRecordUpdate{ExpiresAt: session.ExpiresAt})
	s.activateSession(session, p, inbox)
	inbox = nil
	return nil
}

func (s *Service) traceProxyCheck(admin uint64, record string, e museregister.ProxyCheckEvent) string {
	event := account.MuseRecordEvent{ToProxy: e.Name, ExitIP: e.ExitIP, Country: e.Country}
	if e.Cause != nil {
		failure := classifyStartFailure(e.Cause, false)
		event.Reason, event.Phases = failure.code, failure.phases
	}
	s.trace(admin, record, e.Step, account.MuseRecordUpdate{Event: event})
	return event.Reason
}

func (p *sessionPayload) markProxyCheck(e museregister.ProxyCheckEvent, code string, now time.Time) {
	timing := p.Startup
	switch e.Step {
	case "proxy_check", "proxy_sid_retry":
		changed := e.Step == "proxy_sid_retry"
		if n := len(p.Events); n > 0 {
			previous := p.Events[n-1].State
			changed = changed || previous == "home_eof_sid_retry" || previous == "home_sid_retry"
		}
		timing.SIDChanged = timing.SIDChanged || changed
		timing.ProxyChecks = append(timing.ProxyChecks, ProxyCheckTiming{StartedAt: now.UnixMilli(), Name: e.Name, SIDChanged: changed})
	case "proxy_unavailable", "proxy_ready":
		if n := len(timing.ProxyChecks); n > 0 {
			attempt := &timing.ProxyChecks[n-1]
			attempt.FinishedAt, attempt.ErrorCode = now.UnixMilli(), code
			attempt.ExitIP, attempt.Country = e.ExitIP, e.Country
		}
	}
	p.Events = append(p.Events, sessionEvent{At: now, State: e.Step, Reason: code})
}
