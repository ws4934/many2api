package musereg

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	museregister "github.com/chenyme/grok2api/backend/internal/infra/provider/muse/register"
)

// Transient input. Neither the code nor the chosen ID is persisted for replay.
type sessionCommand struct {
	action    string
	value     string
	automatic bool
	revision  uint64
}

func (s *Service) SubmitOTP(ctx context.Context, id string, admin uint64, code string) (SessionView, error) {
	return s.executeCommand(ctx, id, admin, sessionCommand{action: submitCode, value: code})
}

func (s *Service) ContinueLogin(ctx context.Context, id string, admin uint64) (SessionView, error) {
	return s.executeCommand(ctx, id, admin, sessionCommand{action: approveLogin})
}

func (s *Service) SelectAccount(ctx context.Context, id string, admin uint64, metaID string) (SessionView, error) {
	return s.executeCommand(ctx, id, admin, sessionCommand{action: selectAccount, value: metaID})
}

func (s *Service) ResendOTP(ctx context.Context, id string, admin uint64) (SessionView, error) {
	return s.executeCommand(ctx, id, admin, sessionCommand{action: resendCode})
}

func (s *Service) Cancel(ctx context.Context, id string, admin uint64) (SessionView, error) {
	return s.executeCommand(ctx, id, admin, sessionCommand{action: cancelTask})
}

func (p *sessionPayload) begin(cmd sessionCommand, now, deadline time.Time) error {
	target := p.commandTarget(cmd.action)
	if target == "" {
		if cmd.action == resendCode && p.Kind == "rebind" && p.commandTarget(submitCode) != "" {
			return InputError("换绑会话不支持重发验证码，请重新发起换绑")
		}
		return ErrSessionDone
	}
	switch cmd.action {
	case submitCode:
		if cmd.automatic && (p.Status != "auto_waiting" || p.revision != cmd.revision) {
			return ErrSessionDone
		}
		if cmd.value == "" {
			return InputError("缺少验证码")
		}
	case selectAccount:
		if !p.Reg.CanSelectMetaAccount(cmd.value) {
			return InputError("请选择本次会话中的 Meta 账号")
		}
		if p.Kind == "register" {
			p.LoginApproved = true
		}
	case approveLogin:
		p.LoginApproved = true
		p.Events = append(p.Events, sessionEvent{State: "login_approved", At: now})
		if target == "auto_waiting" {
			p.Deadline = deadline
		}
	}
	p.Status, p.ErrorCode, p.Upstream = target, "", nil
	return nil
}

// Serialize the decision and its durable checkpoint, never the upstream
// round trip. A concurrent click sees the in-flight phase immediately.
// Across processes only the winner of the revision check can run the effect.
func (s *Service) executeCommand(ctx context.Context, id string, admin uint64, cmd sessionCommand) (SessionView, error) {
	if cmd.action == submitCode {
		cmd.value = strings.TrimSpace(cmd.value)
	}
	cfg, r := s.snapshot()
	unlock := s.sessionLock(id)
	session, p, err := s.loadSession(ctx, id, admin)
	if err != nil {
		unlock()
		return SessionView{}, err
	}
	previous := p.Status
	if cmd.action == cancelTask && terminal(previous) {
		s.cleanupSessionRuntime(id)
		unlock()
		return s.view(session, p), nil
	}
	now := s.now()
	if err := p.begin(cmd, now, now.Add(min(cfg.OTPTimeout, session.ExpiresAt.Sub(now)))); err != nil {
		unlock()
		return s.view(session, p), err
	}
	if p.Status == "cancelled" {
		defer unlock()
		return s.finishSession(ctx, session, p)
	}
	err = s.saveSession(ctx, session, p)
	if err == nil && p.Status == "resending" && previous == "auto_waiting" {
		s.stopPolling(id, nil)
	}
	unlock()
	if err != nil {
		if errors.Is(err, errStaleCheckpoint) {
			current, readErr := s.Get(ctx, id, admin)
			if readErr != nil {
				return SessionView{}, readErr
			}
			return current, ErrSessionDone
		}
		return SessionView{}, err
	}
	if cmd.action == approveLogin {
		s.progress(admin, p.RecordID)("login_approved")
	}
	switch p.Status {
	case "auto_waiting":
		s.resumeMailbox(ctx, session, p)
		return s.view(session, p), nil
	case "awaiting_otp":
		return s.view(session, p), nil
	case "resending":
		return s.resend(ctx, session, p, r, previous)
	case "confirming":
		ctx, stop := context.WithTimeout(ctx, min(confirmationBudget, session.ExpiresAt.Sub(s.now())))
		defer stop()
		s.traceConfirmation(session, p, cmd)
		if p.Kind == "rebind" {
			return s.confirmRebind(ctx, session, p, r, cmd.value)
		}
		if (p.Kind == "login" && !p.LoginApproved) || (p.AccountID != 0 && p.LoginApproved) {
			return s.confirmLogin(ctx, session, p, r, cmd)
		}
		return s.confirmRegistration(ctx, session, p, r, cmd)
	default:
		return SessionView{}, ErrSessionStorage
	}
}

func (s *Service) traceConfirmation(session account.AuthSession, p *sessionPayload, cmd sessionCommand) {
	if p.RecordID == "" || cmd.action == approveLogin {
		return
	}
	var change account.MuseRecordUpdate
	if cmd.automatic {
		change.Earlier = []account.MuseRecordEvent{{Step: "code_received", At: s.now()}}
	}
	step := "confirming"
	if p.Kind == "rebind" {
		step = "rebind_confirming"
	} else if cmd.action == selectAccount {
		step = "selecting_account"
	}
	s.trace(session.AdminID, p.RecordID, step, change)
}

func (cmd sessionCommand) finish(ctx context.Context, r *museregister.Registrar, reg *museregister.RegistrationState) (*museregister.RegistrationResult, error) {
	switch cmd.action {
	case selectAccount:
		return r.SelectAccount(ctx, reg, cmd.value)
	case approveLogin:
		return r.FinishLogin(ctx, reg, discardProviderLog)
	case submitCode:
		return r.ConfirmLogin(ctx, reg, cmd.value, discardProviderLog)
	default:
		return nil, ErrSessionDone
	}
}

func (s *Service) resend(ctx context.Context, session account.AuthSession, p *sessionPayload, r *museregister.Registrar, previous string) (SessionView, error) {
	progress := s.progress(session.AdminID, p.RecordID)
	progress("resending")
	p.Status = previous
	if dispatch, err := r.ResendOTP(ctx, p.Reg, discardProviderLog); err != nil {
		problem := classifyProviderFailure(err, "muse_resend_failed")
		p.ErrorCode, p.Upstream = "muse_resend_failed", problem.upstream
		progress("resend_failed")
	} else {
		if p.Startup != nil {
			p.Startup.DispatchPending = dispatch.DispatchPending
			p.Startup.Sent = !dispatch.DispatchPending
		}
		progress(dispatch.DispatchStep())
		if p.Kind == "register" && !p.LoginApproved && p.existingAddress() {
			p.awaitLogin()
		}
	}
	saveCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer stop()
	if err := s.saveSession(saveCtx, session, p); err != nil {
		return SessionView{}, err
	}
	switch p.Status {
	case "awaiting_login":
		progress(p.Status)
	case "auto_waiting":
		s.resumeMailbox(saveCtx, session, p)
	}
	return s.view(session, p), nil
}
