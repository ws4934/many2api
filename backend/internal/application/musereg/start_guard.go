package musereg

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/infra/security"
	"github.com/chenyme/grok2api/backend/internal/repository"
)

type startStore interface {
	ClaimStart(context.Context, account.MuseStartClaim) (string, error)
	ReleaseFailedStart(context.Context, string) error
}

var (
	requestKeyPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,96}$`)
	ErrStartConflict  = errors.New("该账号已有其他操作，或同一请求的参数已变更。请先核对最近任务。")
	ErrStartPending   = errors.New("请求已受理，尚未取得任务结果。请稍后重试或查看最近任务。")
)

type startIntent struct {
	kind, key, id string
	accountID     uint64
	params        any
}

// A request key refers to one intent, not permission to repeat a POST.
// Without a key, an active account or identical interactive start still
// has a single owner. Independent pool allocations by legacy callers remain valid.
func startOnce[T any](ctx context.Context, s *Service, admin uint64, request startIntent, load func(context.Context, string) (T, error), create func(string) (T, error)) (T, error) {
	var empty T
	if admin == 0 {
		return empty, ErrSessionForbidden
	}
	key := request.key
	if key != "" && !requestKeyPattern.MatchString(key) {
		return empty, InputError("无效的任务请求标识")
	}
	id := request.id
	if id == "" {
		id = uuid.NewString()
	}
	store, ok := s.sessions.(startStore)
	if !ok {
		if key != "" {
			return empty, ErrSessionStorage
		}
		return create(id)
	}
	raw, err := json.Marshal(request.params)
	if err != nil {
		return empty, InputError("无效的任务参数")
	}
	// Bind the key to all options without persisting raw addresses or secrets.
	intent := security.HashToken(request.kind + ":" + string(raw))
	owner := strconv.FormatUint(admin, 10)
	scope := "active:" + owner + ":" + intent
	if request.accountID != 0 {
		scope = "account:" + strconv.FormatUint(request.accountID, 10)
	}
	if key != "" {
		key = "request:" + owner + ":" + key
	}
	now := s.now()
	selected, err := store.ClaimStart(ctx, account.MuseStartClaim{TaskID: id, AdminID: admin, Intent: intent, Scope: scope, Key: key, Now: now, HoldUntil: now.Add(registrationStartBudget + time.Minute)})
	if errors.Is(err, repository.ErrNotFound) {
		return empty, ErrSessionNotFound
	}
	if errors.Is(err, repository.ErrConflict) {
		return empty, ErrStartConflict
	}
	if err != nil {
		return empty, ErrSessionStorage
	}
	if selected != id {
		if key == "" {
			return empty, ErrStartConflict
		}
		// A racing submission can see the reservation just before task creation.
		// Only poll the local store, never call the provider a second time.
		for _, delay := range []time.Duration{0, 25 * time.Millisecond, 75 * time.Millisecond, 200 * time.Millisecond, 400 * time.Millisecond} {
			if delay > 0 {
				select {
				case <-ctx.Done():
					return empty, ctx.Err()
				case <-time.After(delay):
				}
			}
			view, err := load(ctx, selected)
			if !errors.Is(err, ErrSessionNotFound) {
				return view, err
			}
		}
		return empty, ErrStartPending
	}
	view, err := create(id)
	if err != nil && !errors.Is(err, ErrNewSessionStorage) {
		release, stop := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer stop()
		if releaseErr := store.ReleaseFailedStart(release, id); releaseErr != nil {
			s.logger.Warn("muse_start_claim_cleanup_failed", "task_id", id)
		}
	}
	return view, err
}

func (s *Service) startSingle(ctx context.Context, admin uint64, request startIntent, create func(string) (SessionView, error)) (SessionView, error) {
	return startOnce(ctx, s, admin, request, func(ctx context.Context, id string) (SessionView, error) { return s.Get(ctx, id, admin) }, create)
}

func (s *Service) Start(ctx context.Context, admin uint64, input StartInput) (SessionView, error) {
	if input.RequestID == "" && !input.AsyncStart && !input.ReviewLogin && input.Email == "" && input.EmailPoolID == 0 {
		return s.startSingleRegistration(ctx, admin, input)
	}
	kind := "register"
	if input.domainLogin {
		kind = "login"
	}
	return s.startSingle(ctx, admin, startIntent{kind: kind, key: input.RequestID, accountID: input.LoginAccountID, params: input}, func(id string) (SessionView, error) {
		input.taskID = id
		return s.startSingleRegistration(ctx, admin, input)
	})
}

func (s *Service) StartLogin(ctx context.Context, admin uint64, input LoginInput) (SessionView, error) {
	if admin == 0 {
		return SessionView{}, ErrSessionForbidden
	}
	if input.Email != "" && input.AccountID == 0 {
		return s.startDomainLogin(ctx, admin, input)
	}
	return s.startSingle(ctx, admin, startIntent{kind: "login", key: input.RequestID, accountID: input.AccountID, params: input}, func(id string) (SessionView, error) {
		return s.startAccountLogin(ctx, admin, input, id)
	})
}

func (s *Service) StartRebind(ctx context.Context, admin uint64, input RebindInput) (SessionView, error) {
	return s.startSingle(ctx, admin, startIntent{kind: "rebind", key: input.RequestID, accountID: input.AccountID, params: input}, func(id string) (SessionView, error) {
		return s.startRebind(ctx, admin, input, id, nil)
	})
}

func (s *Service) StartBatch(ctx context.Context, admin uint64, input BatchInput) (BatchView, error) {
	return startOnce(ctx, s, admin, startIntent{kind: "batch", key: input.RequestID, params: input}, func(ctx context.Context, id string) (BatchView, error) {
		return s.GetBatch(ctx, admin, id)
	}, func(id string) (BatchView, error) {
		return s.startBatch(ctx, admin, input, id)
	})
}
