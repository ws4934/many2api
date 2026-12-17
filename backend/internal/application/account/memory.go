package account

import (
	"context"
	"fmt"
	"strings"
	"time"

	domain "github.com/chenyme/grok2api/backend/internal/domain/account"
)

type memoryManager interface {
	ManageMemory(context.Context, domain.Credential, domain.MemoryAction) (domain.MemoryState, error)
}
type memoryStore interface {
	SaveMemoryState(context.Context, domain.Credential, domain.MemoryState) error
}

func (s *Service) ManageMemory(parent context.Context, id uint64, action domain.MemoryAction) (domain.MemoryState, error) {
	var empty domain.MemoryState
	switch action {
	case domain.MemoryCheck, domain.MemoryEnable, domain.MemoryDisable, domain.MemoryClear:
	default:
		return empty, ErrInvalidInput
	}
	if s.providers == nil {
		return empty, ErrUnsupported
	}
	a, _ := s.providers.Get(domain.ProviderChatGPT)
	adapter, ok := a.(memoryManager)
	store, canSave := s.accounts.(memoryStore)
	if !ok || !canSave {
		return empty, ErrUnsupported
	}
	ctx, cancel := context.WithTimeout(parent, 60*time.Second)
	defer cancel()
	if s.refreshLock != nil {
		release, acquired, err := s.refreshLock.Acquire(ctx, fmt.Sprintf("chatgpt-memory:%d", id), 90*time.Second)
		if err != nil {
			return empty, err
		}
		if !acquired {
			return empty, ErrConflict
		}
		if release != nil {
			defer release()
		}
	}
	c, err := s.accounts.Get(ctx, id)
	if err != nil {
		return empty, mapRepositoryError(err)
	}
	if c.Provider != domain.ProviderChatGPT {
		return empty, ErrUnsupported
	}
	if c.AuthStatus != domain.AuthStatusActive {
		return empty, domain.ErrReauthRequired
	}
	c, err = s.EnsureCredential(ctx, c, false)
	if err != nil {
		return empty, err
	}
	if strings.TrimSpace(c.TeamID) == "" {
		if err := s.SyncAccountIdentity(ctx, id); err != nil {
			return empty, err
		}
		c, err = s.accounts.Get(ctx, id)
		if err != nil {
			return empty, mapRepositoryError(err)
		}
		if c.Provider != domain.ProviderChatGPT || c.AuthStatus != domain.AuthStatusActive || strings.TrimSpace(c.TeamID) == "" {
			return empty, ErrConflict
		}
	}
	// Persist intent before DELETE. After a crash or a lost response the next
	// check verifies the result by reading, never by replaying the mutation.
	if action == domain.MemoryClear {
		now := time.Now().UTC()
		c.Memory.ClearAttemptAt, c.Memory.ClearStatus = &now, "pending"
		if err := store.SaveMemoryState(ctx, c, c.Memory); err != nil {
			return empty, mapRepositoryError(err)
		}
		c.Memory.Revision++
	}
	state, opErr := adapter.ManageMemory(ctx, c, action)
	if opErr != nil && action != domain.MemoryClear {
		return empty, opErr
	}
	writeCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), credentialStateWriteTimeout)
	defer stop()
	if err := store.SaveMemoryState(writeCtx, c, state); err != nil {
		return empty, mapRepositoryError(err)
	}
	state.Revision = c.Memory.Revision + 1
	return state, opErr
}
