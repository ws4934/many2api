package account

import (
	"context"
	"errors"
	"testing"
	"time"

	domain "github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
	"github.com/chenyme/grok2api/backend/internal/infra/provider/chatgpt"
)

type memoryAdapter struct {
	*chatgpt.Adapter
	calls int
}

func (a *memoryAdapter) SyncAccountIdentity(context.Context, domain.Credential) (provider.AccountIdentity, error) {
	return provider.AccountIdentity{TeamID: "resolved"}, nil
}
func (a *memoryAdapter) ManageMemory(_ context.Context, c domain.Credential, action domain.MemoryAction) (domain.MemoryState, error) {
	a.calls++
	if c.TeamID != "resolved" {
		return domain.MemoryState{}, errors.New("missing workspace")
	}
	b := action == domain.MemoryEnable
	now := time.Now().UTC()
	return domain.MemoryState{Enabled: &b, CheckedAt: &now}, nil
}
func TestChatGPTMemoryPersistsAndFilters(t *testing.T) {
	adapter := &memoryAdapter{Adapter: chatgpt.NewAdapter(chatgpt.Config{}, nil, nil, nil)}
	f := newLifecycleFixture(t, adapter)
	ctx := t.Context()
	c, _, err := f.accounts.UpsertByIdentity(ctx, domain.Credential{Provider: domain.ProviderChatGPT, AuthType: domain.AuthTypeOAuth, Name: "a", UserID: "known", SourceKey: "fixture", EncryptedAccessToken: "opaque", Enabled: true, AuthStatus: domain.AuthStatusActive, Priority: 1, MaxConcurrent: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.service.ManageMemory(ctx, c.ID, domain.MemoryDisable); err != nil {
		t.Fatal(err)
	}
	got, err := f.accounts.Get(ctx, c.ID)
	if err != nil || got.TeamID != "resolved" || got.Memory.Enabled == nil || *got.Memory.Enabled || got.Memory.CheckedAt == nil {
		t.Fatalf("snapshot not persisted: %+v err=%v", got.Memory, err)
	}
	for filter, want := range map[string]int64{"disabled": 1, "enabled": 0, "unknown": 0} {
		_, n, err := f.service.List(ctx, 1, 10, "", ListFilter{Provider: "chatgpt", Memory: filter})
		if err != nil || n != want {
			t.Errorf("%s: n=%d err=%v", filter, n, err)
		}
	}
	if err = f.accounts.MarkReauthRequired(ctx, c.ID, "invalid"); err != nil {
		t.Fatal(err)
	}
	_, err = f.service.ManageMemory(ctx, c.ID, domain.MemoryClear)
	if !errors.Is(err, domain.ErrReauthRequired) || adapter.calls != 1 {
		t.Fatal("invalid account not skipped", err)
	}
}

func (*memoryAdapter) CredentialMetadata(domain.Credential) provider.CredentialMetadata {
	return provider.CredentialMetadata{}
}

func TestChatGPTReimportAfterWorkspaceSync(t *testing.T) {
	f := newLifecycleFixture(t, &memoryAdapter{Adapter: chatgpt.NewAdapter(chatgpt.Config{}, nil, nil, nil)})
	ctx := t.Context()
	seed := provider.CredentialSeed{Provider: domain.ProviderChatGPT, AuthType: domain.AuthTypeOAuth, Name: "a", UserID: "known", SourceKey: "import:before", AccessToken: "sample"}
	first, err := f.service.persistImportedSeed(ctx, seed)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.service.SyncAccountIdentity(ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	seed.TeamID, seed.SourceKey = "resolved", "import:after"
	second, err := f.service.persistImportedSeed(ctx, seed)
	if err != nil || second.Created || first.ID != second.ID {
		t.Fatalf("reimport=%+v err=%v", second, err)
	}
}

type rotatingMemoryAdapter struct {
	*memoryAdapter
	rotate  func()
	deletes int
}

func (a *rotatingMemoryAdapter) ManageMemory(_ context.Context, c domain.Credential, action domain.MemoryAction) (domain.MemoryState, error) {
	state := c.Memory
	if state.ClearStatus != "pending" || state.ClearAttemptAt == nil {
		return state, errors.New("missing pending intent")
	}
	if action == domain.MemoryClear {
		a.deletes++
		a.rotate()
	} else if action == domain.MemoryCheck {
		state.ClearStatus = "verified"
	}
	return state, nil
}
func TestMemoryClearSurvivesCredentialRotation(t *testing.T) {
	adapter := &rotatingMemoryAdapter{memoryAdapter: &memoryAdapter{Adapter: chatgpt.NewAdapter(chatgpt.Config{}, nil, nil, nil)}}
	f := newLifecycleFixture(t, adapter)
	ctx := t.Context()
	c, _, err := f.accounts.UpsertByIdentity(ctx, domain.Credential{Provider: domain.ProviderChatGPT, AuthType: domain.AuthTypeOAuth, Name: "a", UserID: "known", TeamID: "resolved", SourceKey: "fixture", EncryptedAccessToken: "opaque", Enabled: true, AuthStatus: domain.AuthStatusActive})
	if err != nil {
		t.Fatal(err)
	}
	adapter.rotate = func() {
		pending, err := f.accounts.Get(ctx, c.ID)
		if err != nil || pending.Memory.ClearStatus != "pending" {
			t.Fatal("DELETE before intent", err)
		}
		if _, err = f.accounts.UpdateTokens(ctx, c.ID, "rotated", "refresh", "", time.Now().Add(time.Hour), 0); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.service.ManageMemory(ctx, c.ID, domain.MemoryClear); err != nil {
		t.Fatal(err)
	}
	state, err := f.service.ManageMemory(ctx, c.ID, domain.MemoryCheck)
	if err != nil || state.ClearStatus != "verified" || adapter.deletes != 1 {
		t.Fatal(state, err)
	}
}

type workspaceMetadataAdapter struct {
	*memoryAdapter
	workspace string
}

func (a *workspaceMetadataAdapter) CredentialMetadata(domain.Credential) provider.CredentialMetadata {
	return provider.CredentialMetadata{WorkspaceID: a.workspace, Plan: "team"}
}

func (a *workspaceMetadataAdapter) SyncQuota(_ context.Context, c domain.Credential) (provider.QuotaSnapshot, error) {
	now := time.Now().UTC()
	return provider.QuotaSnapshot{SyncedAt: now, Windows: []domain.QuotaWindow{{AccountID: c.ID, Mode: "image_gen", Remaining: 3, SyncedAt: &now, Source: domain.QuotaSourceUpstream}}}, nil
}

func TestChatGPTCurrentPlanAndStableWorkspace(t *testing.T) {
	a := &workspaceMetadataAdapter{memoryAdapter: &memoryAdapter{Adapter: chatgpt.NewAdapter(chatgpt.Config{}, nil, nil, nil)}, workspace: "group"}
	f := newLifecycleFixture(t, a)
	ctx := t.Context()
	c, _, err := f.accounts.UpsertByIdentity(ctx, domain.Credential{Provider: domain.ProviderChatGPT, AuthType: domain.AuthTypeOAuth, Name: "test", UserID: "user", TeamID: "group", Plan: "free", SourceKey: "fixture", EncryptedAccessToken: "opaque", Enabled: true, AuthStatus: domain.AuthStatusActive, Priority: 1, MaxConcurrent: 1})
	if err != nil {
		t.Fatal(err)
	}
	list, n, err := f.service.List(ctx, 1, 10, "", ListFilter{Provider: "chatgpt"})
	if err != nil || n != 1 || list[0].Credential.Plan != "team" {
		t.Fatalf("current account plan: n=%v err=%v", n, err)
	}
	if _, err = f.service.RefreshQuotaMode(ctx, c.ID, "image_gen"); err != nil {
		t.Fatal(err)
	}
	if saved, e := f.accounts.Get(ctx, c.ID); e != nil || saved.TeamID != "group" || saved.Plan != "team" {
		t.Fatalf("per-mode sync left the old plan: %s %v", saved.Plan, e)
	}
	if err := f.service.SyncAccountIdentity(ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	a.workspace = "different"
	if _, err = f.service.RefreshQuotaMode(ctx, c.ID, "image_gen"); err != nil {
		t.Fatal(err)
	}
	if err := f.service.SyncAccountIdentity(ctx, c.ID); err != nil {
		t.Fatal(err)
	}
	got, err := f.accounts.Get(ctx, c.ID)
	if err != nil || got.Plan != "team" || got.TeamID != "group" {
		t.Fatalf("stored plan=%q workspace=%q err=%v", got.Plan, got.TeamID, err)
	}
}
