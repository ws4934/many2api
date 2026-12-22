package musereg

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	museregister "github.com/chenyme/grok2api/backend/internal/infra/provider/muse/register"
	"github.com/chenyme/grok2api/backend/internal/repository"
)

type recordStore interface {
	ReconcileUnregisteredGmail(context.Context) error
	ReconcileLoginCheckpoints(context.Context, func(string) bool) error
	RegistrationResults(context.Context, uint64, []string) (map[string]account.MuseRegistrationReceipt, error)
	FinishWithRecord(context.Context, account.AuthSession, string, account.MuseRecordUpdate) error
	CreateRecords(context.Context, []account.MuseRegistrationRecord) error
	UpdateRecord(context.Context, uint64, string, account.MuseRecordUpdate) error
	ListRecords(context.Context, uint64, string, int, int) ([]account.MuseRegistrationRecord, int64, error)
	GetRecord(context.Context, uint64, string) (account.MuseRegistrationRecord, error)
	ClearFinishedRecords(context.Context, uint64) (int64, error)
	ExpireRecords(context.Context, time.Time) error
}

type RecordView struct {
	VerificationKind string                         `json:"verificationKind,omitempty"`
	Upstream         *museregister.UpstreamResponse `json:"upstream,omitempty"`
	ID               string                         `json:"id"`
	Email            string                         `json:"email"`
	Target           string                         `json:"target,omitempty"`
	Proxy            string                         `json:"proxy"`
	LoginOnly        bool                           `json:"loginOnly,omitempty"`
	Batch            bool                           `json:"batch"`
	Status           string                         `json:"status"`
	Result           string                         `json:"result,omitempty"`
	AccountID        uint64                         `json:"accountId,string,omitempty"`
	LastStep         string                         `json:"lastStep"`
	ErrorCode        string                         `json:"errorCode,omitempty"`
	ErrorMessage     string                         `json:"errorMessage,omitempty"`
	CreatedAt        time.Time                      `json:"createdAt"`
	FinishedAt       *time.Time                     `json:"finishedAt,omitempty"`
	Timeline         []account.MuseRecordEvent      `json:"timeline,omitempty"`
}

type RecordPage struct {
	Items    []RecordView `json:"items"`
	Total    int64        `json:"total"`
	Page     int          `json:"page"`
	PageSize int          `json:"pageSize"`
}

func (s *Service) openRecords(ctx context.Context, admin uint64, proxy museregister.TaskProxy, items []*batchItem, batch bool, expires time.Time) error {
	store, ok := s.sessions.(recordStore)
	if !ok {
		return nil
	}
	now := s.now()
	status, step := "running", "started"
	if batch {
		status, step = "queued", "queued"
	}
	events, _ := json.Marshal([]account.MuseRecordEvent{{At: now, Step: step}})
	rows := make([]account.MuseRegistrationRecord, 0, len(items))
	for _, item := range items {
		encrypted, err := s.cipher.Encrypt(item.Email)
		if err != nil {
			return err
		}
		rows = append(rows, account.MuseRegistrationRecord{ID: item.SessionID, AdminID: admin, Batch: batch, EncryptedEmail: encrypted, GroupID: proxy.GroupID, GroupName: proxy.GroupName,
			CreatedAt: now, UpdatedAt: now, ExpiresAt: expires, Timeline: string(events), Status: status, LastStep: step})
	}
	return store.CreateRecords(ctx, rows)
}

// Only fixed local codes cross this boundary. In particular, provider logs
// (which may contain tokens, URLs or upstream error bodies) are not timeline data.
func (s *Service) trace(admin uint64, id, step string, change account.MuseRecordUpdate) {
	change.Event.Step, change.Event.At = step, s.now()
	s.writeTrace(admin, id, change)
}

func (s *Service) attachReceipt(change *account.MuseRecordUpdate, u *museregister.UpstreamResponse) {
	if u == nil {
		return
	}
	change.VerificationKind = u.Verification.Kind
	change.UpstreamStatus = u.HTTPStatus()
	change.EncryptedUpstream = s.sealUpstream(u)
}

func (s *Service) writeTrace(admin uint64, id string, change account.MuseRecordUpdate) {
	if id == "" {
		return
	}
	store, ok := s.sessions.(recordStore)
	if !ok {
		return
	}
	if change.ErrorCode != "" && !knownFailure(change.ErrorCode) {
		change.VerificationKind = ""
		change.ErrorCode = ""
		change.UpstreamStatus = 0
		change.EncryptedUpstream = ""
	}
	if change.Event.Step == "start_failed" {
		s.logger.Warn("muse_registration_start_failed", "task_id", id, "error_code", change.ErrorCode,
			"reason", failureMessage(change.ErrorCode, change.UpstreamStatus), "phases", change.Event.Phases)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := store.UpdateRecord(ctx, admin, id, change); err != nil {
		s.logger.Error("muse_record_update_failed", "step", change.Event.Step)
	}
}

// A batch lives for a single provider call. Only informational steps may wait;
// sending, verification and other checkpoints drain the queue synchronously.
// The timer bounds visibility delay if the next network operation stalls.
type progressBatch struct {
	mu      sync.Mutex
	now     func() time.Time
	write   func(account.MuseRecordUpdate)
	pending []account.MuseRecordEvent
	timer   *time.Timer
}

func (s *Service) batchProgress(admin uint64, id string) *progressBatch {
	if id == "" {
		return nil
	}
	return &progressBatch{now: s.now, write: func(change account.MuseRecordUpdate) {
		s.writeTrace(admin, id, change)
	}}
}

func (b *progressBatch) step(step string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.pending = append(b.pending, account.MuseRecordEvent{Step: step, At: b.now()})
	switch step {
	case "inbox_ready", "home", "auth_ready", "access", "access_rechecked", "contacts_ready":
		if len(b.pending) < 5 {
			if b.timer == nil {
				b.timer = time.AfterFunc(350*time.Millisecond, b.flush)
			}
			return
		}
	}
	b.flushLocked()
}

func (b *progressBatch) flush() {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.flushLocked()
}

func (b *progressBatch) flushLocked() {
	if b.timer != nil {
		b.timer.Stop()
		b.timer = nil
	}
	if n := len(b.pending); n != 0 {
		// Serialize with the timer so a later checkpoint cannot overtake a write.
		b.write(account.MuseRecordUpdate{Earlier: b.pending[:n-1], Event: b.pending[n-1]})
		b.pending = nil
	}
}

func (s *Service) progress(admin uint64, id string) func(string) {
	return func(step string) { s.trace(admin, id, step, account.MuseRecordUpdate{}) }
}

func recordResult(reg *museregister.RegistrationState, saved bool) string {
	if reg.Outcome == account.MuseProduct && !saved {
		return "failed"
	}
	return reg.Outcome.Result(reg.Checkpoint)
}

// A follow-up never replaces the actual registration result. Only the child
// ends the timeline once the handoff has succeeded.
func terminalRecord(p *sessionPayload) account.MuseRecordUpdate {
	if p.RecordID == "" || !terminal(p.Status) {
		return account.MuseRecordUpdate{}
	}
	change := account.MuseRecordUpdate{Finish: true, LoginOnly: p.LoginApproved}
	if p.Status == "failed" {
		change.Event.Phases = p.failedPhases
	}
	step := "finished"
	switch {
	case p.Kind == "rebind" || p.Registered != nil:
		if p.Kind == "register" && p.Status == "done" {
			return account.MuseRecordUpdate{}
		}
		switch p.Status {
		case "done":
			step = "released"
			if p.Result != nil && p.Result.KeptOldEmail {
				step = "retained"
			}
		case "cancelled":
			step = "rebind_cancelled"
		default:
			step = "rebind_failed"
			if p.bindingReview() {
				step = "binding_review"
			}
		}
	case p.Status == "cancelled":
		step, change.Result = "cancelled", "cancelled"
	case p.Status != "done" || (p.RegistrationResult != "" && p.RegistrationResult != "success"):
		change.Result, step = p.RegistrationResult, p.RegistrationResult
		if p.Status == "done" && p.FollowUp != nil {
			step = "rebind_skipped"
		}
		change.Attempted = true
		if p.Reg != nil && p.Reg.TaskProxy != nil {
			change.GroupID, change.GroupName = p.Reg.TaskProxy.GroupID, p.Reg.TaskProxy.GroupName
		}
	}
	if n := len(p.Events); n > 0 && p.Events[n-1].State == "waitlist_verification" {
		change.Earlier = append(change.Earlier, account.MuseRecordEvent{Step: "waitlist_verification", At: p.Events[n-1].At})
	}
	if p.ErrorCode == "session_expired" && p.Kind != "rebind" && p.Registered == nil {
		step = "expired"
	}
	if p.ErrorCode == "muse_account_selection_required" {
		step = "account_selection_required"
	}
	change.Event.Step = step
	return change
}

func (s *Service) recordView(row account.MuseRegistrationRecord) (RecordView, error) {
	email, err := s.cipher.Decrypt(row.EncryptedEmail)
	if err != nil {
		return RecordView{}, err
	}
	v := RecordView{ID: row.ID, VerificationKind: row.VerificationKind, Email: email, Batch: row.Batch, LoginOnly: row.LoginOnly, Proxy: row.GroupName, Status: row.Status, Result: row.Result, AccountID: row.AccountID,
		CreatedAt: row.CreatedAt, FinishedAt: row.FinishedAt, LastStep: row.LastStep, ErrorMessage: failureMessage(row.ErrorCode, row.UpstreamStatus)}
	if v.ErrorMessage != "" {
		v.ErrorCode = row.ErrorCode
	} else if row.Status == "failed" || row.LastStep == "rebind_failed" {
		v.ErrorMessage = "此记录未保存具体失败原因"
	}
	if row.EncryptedTarget != "" {
		v.Target, err = s.cipher.Decrypt(row.EncryptedTarget)
		if err != nil {
			return RecordView{}, err
		}
	}
	// ListRecords omits the encrypted response; only the owner's detail
	// carries the full receipt, whether or not the task reported an error.
	if row.EncryptedUpstream != "" {
		v.Upstream = s.openUpstream(row.EncryptedUpstream)
		if v.Upstream != nil {
			v.Upstream.RecoverVerification(v.ErrorCode)
			if v.Upstream.Verification.Kind != "" {
				v.VerificationKind = v.Upstream.Verification.Kind
			}
		}
		if code := receiptCode(v.ErrorCode, v.Upstream); code != v.ErrorCode {
			v.ErrorCode, v.ErrorMessage = code, failureMessage(code, row.UpstreamStatus)
			if code == "muse_confirm_challenge" && v.Status == "failed" && v.Result == "failed" {
				v.Status, v.Result, v.LastStep = "checkpoint", "checkpoint", "checkpoint"
			}
		}
	}
	// The list does not load the receipt, so it cannot determine delivery.
	if row.EncryptedUpstream == "" && row.ErrorCode == "muse_send_otp_failed" && (row.UpstreamStatus == 200 || row.UpstreamStatus == 201) {
		v.ErrorMessage = "发码响应未通过本地校验，请查看任务详情"
	}
	if row.Timeline != "" {
		if err = json.Unmarshal([]byte(row.Timeline), &v.Timeline); err != nil {
			return RecordView{}, err
		}
		if n := len(v.Timeline); n >= 2 && maskedSetupReceipt(v.ErrorCode, v.Upstream, v.Timeline[n-2].Step, v.Timeline[n-1].Step) {
			v.ErrorMessage = missingSetupReceipt
		}
		for i := range v.Timeline {
			event := &v.Timeline[i]
			if i == len(v.Timeline)-1 && event.Step == "failed" {
				switch {
				case v.ErrorCode == "muse_account_selection_required":
					event.Step, v.LastStep = "account_selection_required", "account_selection_required"
				case v.Status == "checkpoint" && v.VerificationKind == "web":
					event.Step = "checkpoint"
				}
			}
			switch event.Step {
			case "proxy_rotated", "proxy_unavailable":
				event.Reason = failureMessage(event.Reason, 0)
			case "proxy_sid_rotated":
				// Only expose known local codes for translation in the timeline.
				if !slices.Contains([]string{"waitlist", "geo_blocked", "access_error"}, event.Reason) {
					event.Reason = ""
				}
			default:
				event.Reason = manualReasons[event.Reason]
			}
		}
	}
	if v.Upstream != nil {
		v.ErrorMessage = withUpstreamMessage(v.ErrorMessage, v.Upstream.Message)
	}
	return v, nil
}

func (s *Service) Records(ctx context.Context, admin uint64, status string, page, size int) (RecordPage, error) {
	store, ok := s.sessions.(recordStore)
	if admin == 0 || !ok {
		return RecordPage{}, ErrSessionForbidden
	}
	if page < 1 || page > 10000000 || size < 1 || size > 100 || !slices.Contains([]string{"", "queued", "running", "success", "age", "face", "checkpoint", "waitlist", "blocked", "failed", "cancelled"}, status) {
		return RecordPage{}, InputError("无效的筛选或分页参数")
	}
	rows, count, err := store.ListRecords(ctx, admin, status, page, size)
	if err != nil {
		return RecordPage{}, err
	}
	out := RecordPage{Page: page, PageSize: size, Total: count, Items: make([]RecordView, 0, len(rows))}
	for _, row := range rows {
		item, err := s.recordView(row)
		if err != nil {
			return RecordPage{}, err
		}
		out.Items = append(out.Items, item)
	}
	return out, nil
}

func (s *Service) Record(ctx context.Context, admin uint64, id string) (RecordView, error) {
	store, ok := s.sessions.(recordStore)
	if admin == 0 || !ok {
		return RecordView{}, ErrSessionForbidden
	}
	row, err := store.GetRecord(ctx, admin, id)
	if errors.Is(err, repository.ErrNotFound) {
		return RecordView{}, ErrSessionNotFound
	}
	if err != nil {
		return RecordView{}, err
	}
	return s.recordView(row)
}

func (s *Service) ClearFinishedRecords(ctx context.Context, admin uint64) (int64, error) {
	store, ok := s.sessions.(recordStore)
	if admin == 0 || !ok {
		return 0, ErrSessionForbidden
	}
	return store.ClearFinishedRecords(ctx, admin)
}
