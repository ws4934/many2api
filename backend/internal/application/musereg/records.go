package musereg

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	museregister "github.com/chenyme/grok2api/backend/internal/infra/provider/muse/register"
	"github.com/chenyme/grok2api/backend/internal/repository"
)

type recordStore interface {
	CreateRecords(context.Context, []account.MuseRegistrationRecord) error
	UpdateRecord(context.Context, uint64, string, account.MuseRecordUpdate) error
	ListRecords(context.Context, uint64, string, int, int) ([]account.MuseRegistrationRecord, int64, error)
	GetRecord(context.Context, uint64, string) (account.MuseRegistrationRecord, error)
	ClearFinishedRecords(context.Context, uint64) (int64, error)
	ExpireRecords(context.Context, time.Time) error
}

type RecordView struct {
	ID           string                    `json:"id"`
	Email        string                    `json:"email"`
	Target       string                    `json:"target,omitempty"`
	Proxy        string                    `json:"proxy"`
	Batch        bool                      `json:"batch"`
	Status       string                    `json:"status"`
	Result       string                    `json:"result,omitempty"`
	AccountID    uint64                    `json:"accountId,string,omitempty"`
	LastStep     string                    `json:"lastStep"`
	ErrorMessage string                    `json:"errorMessage,omitempty"`
	CreatedAt    time.Time                 `json:"createdAt"`
	FinishedAt   *time.Time                `json:"finishedAt,omitempty"`
	Timeline     []account.MuseRecordEvent `json:"timeline,omitempty"`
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
		rows = append(rows, account.MuseRegistrationRecord{ID: item.SessionID, AdminID: admin, Batch: batch, EncryptedEmail: encrypted, GroupName: proxy.GroupName,
			CreatedAt: now, UpdatedAt: now, ExpiresAt: expires, Timeline: string(events), Status: status, LastStep: step})
	}
	return store.CreateRecords(ctx, rows)
}

// Only fixed local codes cross this boundary. In particular, provider logs
// (which may contain tokens, URLs or upstream error bodies) are not timeline data.
func (s *Service) trace(admin uint64, id, step string, change account.MuseRecordUpdate) {
	if id == "" {
		return
	}
	store, ok := s.sessions.(recordStore)
	if !ok {
		return
	}
	change.Event = account.MuseRecordEvent{Step: step, At: s.now()}
	if errorMessages[change.ErrorCode] == "" {
		change.ErrorCode = ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := store.UpdateRecord(ctx, admin, id, change); err != nil {
		s.logger.Error("muse_record_update_failed", "step", step)
	}
}

func (s *Service) progress(admin uint64, id string) func(string) {
	return func(step string) { s.trace(admin, id, step, account.MuseRecordUpdate{}) }
}

func recordResult(reg *museregister.RegistrationState, saved bool) string {
	switch reg.Outcome {
	case account.MuseProduct:
		if saved {
			return "success"
		}
	case account.MuseWaitlist:
		return "waitlist"
	case account.MuseCheckpoint:
		switch reg.Checkpoint {
		case "age", "face":
			return reg.Checkpoint
		default:
			return "checkpoint"
		}
	}
	return "failed"
}

// A follow-up never replaces the actual registration result. Only the child
// ends the timeline once the handoff has succeeded.
func (s *Service) endRecord(admin uint64, id, kind, status, code string, reg *museregister.RegistrationState, following bool) {
	if id == "" {
		return
	}
	change := account.MuseRecordUpdate{Finish: true, ErrorCode: code}
	step := "finished"
	switch {
	case kind == "rebind" || following:
		if kind == "register" && status == "done" {
			return
		}
		switch status {
		case "done":
			step = "released"
		case "cancelled":
			step = "rebind_cancelled"
		default:
			step = "rebind_failed"
		}
	case status == "cancelled":
		step, change.Result = "cancelled", "cancelled"
	case status != "done":
		change.Result = recordResult(reg, false)
		step = change.Result
		// The shared upstream error also covers waitlists and identity checks.
		// Prefer the specific result over an unrelated region/age warning.
		if code == "geo_blocked" && change.Result != "failed" {
			change.ErrorCode = ""
		}
	}
	s.trace(admin, id, step, change)
}

func (s *Service) recordView(row account.MuseRegistrationRecord) (RecordView, error) {
	email, err := s.cipher.Decrypt(row.EncryptedEmail)
	if err != nil {
		return RecordView{}, err
	}
	v := RecordView{ID: row.ID, Email: email, Batch: row.Batch, Proxy: row.GroupName, Status: row.Status, Result: row.Result, AccountID: row.AccountID,
		CreatedAt: row.CreatedAt, FinishedAt: row.FinishedAt, LastStep: row.LastStep, ErrorMessage: errorMessages[row.ErrorCode]}
	if row.EncryptedTarget != "" {
		v.Target, err = s.cipher.Decrypt(row.EncryptedTarget)
		if err != nil {
			return RecordView{}, err
		}
	}
	if row.Timeline != "" {
		if err = json.Unmarshal([]byte(row.Timeline), &v.Timeline); err != nil {
			return RecordView{}, err
		}
	}
	return v, nil
}

func (s *Service) Records(ctx context.Context, admin uint64, status string, page, size int) (RecordPage, error) {
	store, ok := s.sessions.(recordStore)
	if admin == 0 || !ok {
		return RecordPage{}, ErrSessionForbidden
	}
	if page < 1 || page > 10000000 || size < 1 || size > 100 || !slices.Contains([]string{"", "queued", "running", "success", "age", "face", "checkpoint", "waitlist", "failed", "cancelled"}, status) {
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
