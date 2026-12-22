package musereg

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	accountdomain "github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/google/uuid"

	"github.com/chenyme/grok2api/backend/internal/domain/emailpool"
	museregister "github.com/chenyme/grok2api/backend/internal/infra/provider/muse/register"
	"github.com/chenyme/grok2api/backend/internal/repository"
)

const defaultBatchMaxEmails = 20

const batchKind = "muse_batch"

func batchLimit(cfg Config) int {
	if cfg.BatchMaxEmails > 0 {
		return cfg.BatchMaxEmails
	}
	return defaultBatchMaxEmails
}

type BatchInput struct {
	Lines           []string `json:"lines"`
	Emails          []string `json:"emails"`
	EmailsText      string   `json:"emailsText"`
	InviteMode      string   `json:"inviteMode,omitempty"`
	InviteCodes     []string `json:"inviteCodes"`
	UsePool         bool     `json:"usePool"`
	ProxyProfileID  uint64   `json:"proxyProfileId,string,omitempty"`
	AutoRotateProxy bool     `json:"autoRotateProxy,omitempty"`
	BackupProxyIDs  []string `json:"backupProxyIds,omitempty"`
}

type BatchItemView struct {
	Actions            []string                       `json:"actions,omitempty"`
	MetaAccounts       []museregister.MetaAccount     `json:"metaAccounts,omitempty"`
	Upstream           *museregister.UpstreamResponse `json:"upstream,omitempty"`
	ManualReason       string                         `json:"manualReason,omitempty"`
	RegistrationResult string                         `json:"registrationResult,omitempty"`
	Index              int                            `json:"index"`
	Email              string                         `json:"email"`
	Provider           string                         `json:"provider"`
	State              string                         `json:"state"`
	SessionID          string                         `json:"sessionId,omitempty"`
	Result             *ResultView                    `json:"result,omitempty"`
	ErrorCode          string                         `json:"errorCode,omitempty"`
	ErrorMessage       string                         `json:"errorMessage,omitempty"`
}

type BatchView struct {
	WaitingAccess int             `json:"waitingAccess"`
	Cancelled     int             `json:"cancelled"`
	ID            string          `json:"id"`
	State         string          `json:"state"`
	Total         int             `json:"total"`
	Completed     int             `json:"completed"`
	Succeeded     int             `json:"succeeded"`
	Failed        int             `json:"failed"`
	CreatedAt     time.Time       `json:"createdAt"`
	UpdatedAt     time.Time       `json:"updatedAt"`
	Items         []BatchItemView `json:"items"`
}

type mailInput struct {
	Email, Provider, Credential string
}
type batchItem struct {
	Upstream           *museregister.UpstreamResponse
	ManualReason       string
	RegistrationResult string
	Email              string
	Provider           string
	PoolID             uint64
	State              string
	SessionID          string
	Result             *ResultView
	ErrorCode          string
	ErrorMessage       string
}

type batchTask struct {
	ID          string
	AdminID     uint64
	State       string
	InviteCodes []string
	CreatedAt   time.Time
	UpdatedAt   time.Time
	Items       []*batchItem
	Proxy       museregister.TaskProxy
	Backups     []museregister.TaskProxy `json:",omitempty"`
	ExpiresAt   time.Time
}

var batchEmailRe = regexp.MustCompile(`^[A-Za-z0-9._%+\-]+@[A-Za-z0-9.\-]+\.[A-Za-z]{2,}$`)

func validateGmailCredential(parts []string) error {
	switch len(parts) {
	case 3:
		if strings.TrimSpace(parts[0]) == "" || strings.TrimSpace(parts[1]) == "" || strings.TrimSpace(parts[2]) == "" {
			return errors.New("Gmail OAuth 凭据不完整（需要 client_id----client_secret----refresh_token）")
		}
		return nil
	case 1:
		token := strings.TrimSpace(parts[0])
		if strings.HasPrefix(token, "access:") {
			token = strings.TrimPrefix(token, "access:")
		}
		if strings.HasPrefix(token, "ya29.") {
			return nil
		}
		return errors.New("Gmail 需要 email----client_id----client_secret----refresh_token 或 access token（ya29. 开头）")
	default:
		return errors.New("Gmail 凭据格式应为 email----client_id----client_secret----refresh_token")
	}
}

func validateGmailAddress(email string) error {
	if len(email) > 254 || !batchEmailRe.MatchString(email) {
		return errors.New("邮箱格式无效")
	}
	at := strings.LastIndex(email, "@")
	domain := email[at+1:]
	if domain != "gmail.com" && domain != "googlemail.com" {
		return errors.New("注册仅支持 Gmail 邮箱")
	}
	return nil
}

func parseBatchLine(line string) (mailInput, error) {
	line = strings.TrimSpace(line)
	if line == "" {
		return mailInput{}, errors.New("空行")
	}
	parts := strings.Split(line, "----")
	email := strings.ToLower(strings.TrimSpace(parts[0]))
	if err := validateGmailAddress(email); err != nil {
		return mailInput{}, err
	}
	credParts := parts[1:]
	if err := validateGmailCredential(credParts); err != nil {
		return mailInput{}, err
	}
	return mailInput{Email: email, Provider: emailpool.KindGmail, Credential: strings.Join(credParts, "----")}, nil
}

func (s *Service) StartBatch(ctx context.Context, adminID uint64, input BatchInput) (BatchView, error) {
	if adminID == 0 {
		return BatchView{}, ErrSessionForbidden
	}
	cfg, _ := s.snapshot()
	inviteCodes, err := cfg.resolveInviteCodes(input.InviteMode, input.InviteCodes)
	if err != nil {
		return BatchView{}, err
	}
	proxy, backups, err := s.registrationRoutes(ctx, input.ProxyProfileID, input.AutoRotateProxy, input.BackupProxyIDs)
	if err != nil {
		return BatchView{}, err
	}

	limit := batchLimit(cfg)
	batchID := uuid.NewString()
	items := make([]*batchItem, 0)
	if input.UsePool {
		if s.pool == nil {
			return BatchView{}, InputError("邮箱池未初始化")
		}
		entries, err := s.pool.AvailableGmail(ctx, limit)
		if err != nil {
			return BatchView{}, err
		}
		for _, entry := range entries {
			items = append(items, &batchItem{Email: strings.ToLower(entry.Email), Provider: emailpool.KindGmail, PoolID: entry.ID, State: "pending"})
		}
		if len(items) == 0 {
			return BatchView{}, InputError("邮箱池没有可用的 Gmail 邮箱，请先添加或释放邮箱")
		}
	} else {
		lines := make([]string, 0, len(input.Lines)+len(input.Emails))
		lines = append(lines, input.Lines...)
		lines = append(lines, input.Emails...)
		if strings.TrimSpace(input.EmailsText) != "" {
			lines = append(lines, strings.Split(input.EmailsText, "\n")...)
		}
		cleaned := make([]string, 0, len(lines))
		for _, line := range lines {
			if strings.TrimSpace(line) != "" {
				cleaned = append(cleaned, strings.TrimSpace(line))
			}
		}
		if len(cleaned) == 0 {
			return BatchView{}, InputError("请至少输入一个 Gmail 邮箱")
		}
		if len(cleaned) > limit {
			return BatchView{}, InputError(fmt.Sprintf("批量任务最多支持 %d 个邮箱（可在设置中调整 batchMaxEmails）", limit))
		}
		seen := map[string]bool{}
		var inputs []mailInput
		for index, line := range cleaned {
			item, err := parseBatchLine(line)
			if err != nil {
				return BatchView{}, InputError(fmt.Sprintf("第 %d 行：%v", index+1, err))
			}
			if seen[item.Email] {
				return BatchView{}, InputError(fmt.Sprintf("第 %d 行：邮箱重复 %s", index+1, item.Email))
			}
			seen[item.Email] = true
			inputs = append(inputs, item)
		}
		if s.pool == nil {
			return BatchView{}, InputError("邮箱池未初始化")
		}
		saved, _, err := s.importGmail(ctx, inputs, true)
		if err != nil {
			return BatchView{}, err
		}
		ids := map[string]uint64{}
		for _, row := range saved {
			ids[row.Email] = row.ID
		}
		for _, v := range inputs {
			if ids[v.Email] == 0 {
				return BatchView{}, ErrSessionStorage
			}
			items = append(items, &batchItem{Email: v.Email, Provider: v.Provider, PoolID: ids[v.Email], State: "pending"})
		}
	}
	now := s.now().Truncate(time.Microsecond)
	for _, item := range items {
		item.SessionID = uuid.NewString()
	}
	task := &batchTask{ID: batchID, AdminID: adminID, State: "running", InviteCodes: inviteCodes, CreatedAt: now, UpdatedAt: now, Items: items, Proxy: proxy, Backups: backups,
		ExpiresAt: now.Add(24*time.Hour + time.Duration(len(items))*cfg.SessionTTL).Truncate(time.Microsecond)}
	session := accountdomain.AuthSession{TaskType: "batch", ID: batchID, Kind: batchKind, AdminID: adminID, Provider: accountdomain.ProviderMuse, ExpiresAt: task.ExpiresAt}
	if err := s.storeBatch(ctx, session, task, true); err != nil {
		return BatchView{}, err
	}
	if err := s.openRecords(ctx, adminID, proxy, items, true, task.ExpiresAt); err != nil {
		// The batch checkpoint may already exist: do not launch an untracked runner.
		if removeErr := s.sessions.Delete(context.WithoutCancel(ctx), batchID); removeErr != nil {
			s.logger.Error("muse_batch_rollback_failed")
		}
		return BatchView{}, err
	}
	s.runBatch(batchID, adminID)
	return s.batchView(task), nil
}

func (s *Service) storeBatch(ctx context.Context, session accountdomain.AuthSession, task *batchTask, create bool) error {
	session.Finished = terminal(task.State)
	if session.Finished {
		task.InviteCodes = nil
		task.Proxy = museregister.TaskProxy{}
		task.Backups = nil
	}
	task.UpdatedAt = s.now()
	data, err := json.Marshal(task)
	if err != nil {
		return err
	}
	session.EncryptedState, err = s.cipher.Encrypt(string(data))
	if err != nil {
		return err
	}
	if create {
		return s.sessions.Create(ctx, session)
	}
	return s.sessions.Update(ctx, session)
}

func (s *Service) loadBatch(ctx context.Context, adminID uint64, id string) (accountdomain.AuthSession, *batchTask, error) {
	session, err := s.sessions.Get(ctx, id, s.now())
	if errors.Is(err, repository.ErrNotFound) {
		return session, nil, ErrSessionNotFound
	}
	if err != nil {
		return session, nil, ErrSessionStorage
	}
	if adminID == 0 || session.AdminID != adminID {
		return session, nil, ErrSessionForbidden
	}
	if session.Kind != batchKind || session.Provider != accountdomain.ProviderMuse {
		return session, nil, ErrSessionNotFound
	}
	raw, err := s.cipher.Decrypt(session.EncryptedState)
	var task batchTask
	if err != nil || json.Unmarshal([]byte(raw), &task) != nil || task.ID != id || task.AdminID != adminID || !task.ExpiresAt.Equal(session.ExpiresAt) {
		return session, nil, ErrSessionStorage
	}
	// Legacy checkpoints recorded session completion, not product access.
	// Reconcile only those items using this authenticated batch's own IDs.
	var missing []string
	for _, item := range task.Items {
		if item.RegistrationResult == "" && (item.State == "done" || item.State == "blocked") && item.SessionID != "" {
			missing = append(missing, item.SessionID)
		}
	}
	if len(missing) > 0 {
		results, err := s.batchResults(ctx, adminID, missing)
		if err != nil {
			return session, nil, err
		}
		for _, item := range task.Items {
			if item.RegistrationResult == "" {
				item.RegistrationResult = results[item.SessionID]
			}
		}
	}
	return session, &task, nil
}

func (s *Service) batchResults(ctx context.Context, adminID uint64, ids []string) (map[string]string, error) {
	store, ok := s.sessions.(recordStore)
	if !ok {
		return nil, nil
	}
	rows, err := store.RegistrationResults(ctx, adminID, ids)
	if err != nil {
		return nil, ErrSessionStorage
	}
	return rows, nil
}

func (s *Service) GetBatch(ctx context.Context, adminID uint64, id string) (BatchView, error) {
	_, task, err := s.loadBatch(ctx, adminID, id)
	if err != nil {
		return BatchView{}, err
	}
	view := s.batchView(task)
	// Decisions belong to the live child. Never store a second copy of a
	// challenge in the parent or present expired actions during cancellation.
	if task.State == "running" {
		for i := range view.Items {
			item := &view.Items[i]
			if terminal(item.State) || item.State == "pending" || item.SessionID == "" {
				continue
			}
			child, err := s.Get(ctx, item.SessionID, adminID)
			if err == nil && child.Kind == "register" && !terminal(child.State) {
				item.State, item.Actions, item.MetaAccounts = child.State, child.Actions, child.MetaAccounts
				item.Upstream, item.ManualReason = child.Upstream, child.ManualReason
			}
			break
		}
	}
	return view, nil
}

func (s *Service) CancelBatch(ctx context.Context, adminID uint64, id string) (BatchView, error) {
	for {
		session, task, err := s.loadBatch(ctx, adminID, id)
		if err != nil {
			return BatchView{}, err
		}
		if terminal(task.State) || task.State == "cancelling" {
			return s.batchView(task), nil
		}
		task.State = "cancelling"
		if err = s.storeBatch(ctx, session, task, false); errors.Is(err, repository.ErrConflict) {
			continue
		} else if err != nil {
			return BatchView{}, err
		}
		s.mu.Lock()
		cancel := s.batchCancels[id]
		s.mu.Unlock()
		if cancel != nil {
			cancel()
		} else {
			s.runBatch(id, adminID)
		}
		return s.batchView(task), nil
	}
}

// A batch is a durable list of mailbox IDs, not a second registration flow.
// A child ID is checkpointed before starting; never replay a possibly sent OTP.
func (s *Service) runBatch(id string, adminID uint64) {
	s.mu.Lock()
	if s.batchCancels[id] != nil {
		s.mu.Unlock()
		return
	}
	parent := s.workerContext()
	ctx, cancel := context.WithCancel(parent)
	s.batchCancels[id] = cancel
	s.mu.Unlock()
	go func() {
		defer func() { cancel(); s.mu.Lock(); delete(s.batchCancels, id); s.mu.Unlock() }()
		for parent.Err() == nil {
			session, task, err := s.loadBatch(parent, adminID, id)
			if err != nil || terminal(task.State) {
				return
			}
			wait, err := s.advanceBatch(parent, ctx, session, task)
			if err != nil && !errors.Is(err, repository.ErrConflict) {
				s.logger.Error("muse_batch_checkpoint_failed")
				return
			}
			if wait {
				select {
				case <-parent.Done():
					return
				case <-time.After(time.Second):
				}
			}
		}
	}()
}

func (s *Service) advanceBatch(parent, ctx context.Context, session accountdomain.AuthSession, task *batchTask) (bool, error) {
	cancelling := task.State == "cancelling"
	var current *batchItem
	for _, item := range task.Items {
		if terminal(item.State) {
			continue
		}
		if cancelling && item.State == "pending" {
			item.State = "cancelled"
			s.trace(task.AdminID, item.SessionID, "cancelled", accountdomain.MuseRecordUpdate{Result: "cancelled", Finish: true})
			continue
		}
		if current == nil {
			current = item
		}
	}
	if current == nil {
		// Batch execution and product access are separate. A waitlist
		// is a completed access decision, not an execution failure.
		switch {
		case cancelling:
			task.State = "cancelled"
		case !slices.ContainsFunc(task.Items, func(item *batchItem) bool { return item.State == "done" || item.State == "cancelled" }):
			task.State = "failed"
		default:
			task.State = "done"
		}
		return false, s.storeBatch(parent, session, task, false)
	}
	if current.State == "pending" {
		legacy := current.SessionID == ""
		if legacy {
			current.SessionID = uuid.NewString()
		}
		current.State = "starting"
		if err := s.storeBatch(parent, session, task, false); err != nil {
			return false, err
		}
		session.Revision++
		if legacy {
			if err := s.openRecords(parent, task.AdminID, task.Proxy, []*batchItem{current}, true, task.ExpiresAt); err != nil {
				return false, err
			}
		}
		s.progress(task.AdminID, current.SessionID)("started")
		mode := "custom"
		if len(task.InviteCodes) == 0 {
			mode = "none"
		}
		view, err := s.startRegistration(ctx, task.AdminID, StartInput{EmailPoolID: current.PoolID, InviteMode: mode, InviteCodes: task.InviteCodes}, task.Proxy, task.Backups, current.SessionID)
		if err != nil {
			current.State, current.ErrorCode, current.ErrorMessage = "failed", "start_failed", "未能启动该邮箱的注册会话"
			var inputErr InputError
			var startErr *StartFailure
			switch {
			case ctx.Err() != nil:
				current.State, current.ErrorCode, current.ErrorMessage = "cancelled", "", ""
			case errors.As(err, &startErr):
				current.ErrorCode, current.ErrorMessage, current.Upstream = startErr.code, startErr.Error(), startErr.upstream
			case errors.As(err, &inputErr):
				current.ErrorMessage = inputErr.Error()
			case errors.Is(err, ErrTaskProxy):
				current.ErrorCode, current.ErrorMessage = ErrTaskProxy.Code, ErrTaskProxy.Message
			case errors.Is(err, ErrNewSessionStorage):
				current.ErrorMessage = ErrNewSessionStorage.Error()
			}
			s.trace(task.AdminID, current.SessionID, current.State, accountdomain.MuseRecordUpdate{Result: current.State, Finish: true, ErrorCode: current.ErrorCode})
		} else {
			current.State = view.State
		}
		return false, s.storeBatch(parent, session, task, false)
	}
	view, err := s.Get(parent, current.SessionID, task.AdminID)
	if errors.Is(err, ErrSessionNotFound) {
		// A remote starter may still be waiting for the Gmail preflight.
		if current.State == "starting" && ctx.Err() == nil && s.now().Sub(task.UpdatedAt) < registrationStartBudget {
			return true, nil
		}
		results, err := s.batchResults(parent, task.AdminID, []string{current.SessionID})
		if err != nil {
			return false, err
		}
		// A batch outlives its interactive children. Do not turn a committed
		// result into a timeout (or a later cancellation) on recovery.
		if result := results[current.SessionID]; result != "" {
			current.RegistrationResult = result
			switch result {
			case "success", "waitlist", "age", "face", "checkpoint":
				current.State = "done"
			case "cancelled":
				current.State = "cancelled"
			case "failed":
				current.State = "failed"
			default:
				current.State = "blocked"
			}
			return false, s.storeBatch(parent, session, task, false)
		}
		if cancelling {
			current.State = "cancelled"
		} else {
			current.State, current.ErrorCode, current.ErrorMessage = "failed", "session_expired", "注册会话不存在或已过期，请核对邮箱状态"
		}
		s.trace(task.AdminID, current.SessionID, current.State, accountdomain.MuseRecordUpdate{Result: current.State, Finish: true, ErrorCode: "interrupted"})
	} else if err != nil {
		return true, nil
	} else {
		if cancelling && !terminal(view.State) {
			view, err = s.Cancel(parent, current.SessionID, task.AdminID)
			if err != nil {
				return true, nil
			}
		}
		if view.State == current.State {
			return true, nil
		}
		current.Upstream, current.ManualReason = view.Upstream, view.ManualReason
		current.RegistrationResult = view.RegistrationResult
		current.State, current.Result, current.ErrorCode, current.ErrorMessage = view.State, view.Result, view.ErrorCode, view.ErrorMessage
	}
	return false, s.storeBatch(parent, session, task, false)
}

func (s *Service) batchView(task *batchTask) BatchView {
	view := BatchView{
		ID: task.ID, State: task.State, Total: len(task.Items),
		CreatedAt: task.CreatedAt, UpdatedAt: task.UpdatedAt,
		Items: make([]BatchItemView, 0, len(task.Items)),
	}
	for index, item := range task.Items {
		iv := BatchItemView{
			Index: index + 1, Email: item.Email, Provider: item.Provider, State: item.State, RegistrationResult: item.RegistrationResult,
			SessionID: item.SessionID, Result: item.Result, ErrorCode: item.ErrorCode, ErrorMessage: item.ErrorMessage, Upstream: item.Upstream.Safe(), ManualReason: item.ManualReason,
		}
		if terminal(item.State) {
			view.Completed++
			switch item.RegistrationResult {
			case "success":
				view.Succeeded++
			case "waitlist", "age", "face", "checkpoint":
				view.WaitingAccess++
			default:
				if item.State == "cancelled" {
					view.Cancelled++
				} else {
					view.Failed++
				}
			}
		}
		view.Items = append(view.Items, iv)
	}
	return view
}
