package memory

import (
	"errors"
	"testing"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/repository"
)

func TestDeviceSessionCreateRejectsCollision(t *testing.T) {
	ctx := t.Context()
	store := NewDeviceSessionStore()
	original := account.AuthSession{ID: "shared", AdminID: 1, Provider: account.ProviderBuild, Kind: "device", EncryptedState: "old", ExpiresAt: time.Now().Add(time.Hour)}
	if err := store.Create(ctx, original); err != nil {
		t.Fatal(err)
	}
	if err := store.Create(ctx, original); !errors.Is(err, repository.ErrConflict) {
		t.Fatalf("duplicate creation returned %v", err)
	}
	for name, change := range map[string]func(*account.AuthSession){
		"owner":    func(v *account.AuthSession) { v.AdminID++ },
		"provider": func(v *account.AuthSession) { v.Provider = account.ProviderMuse },
		"kind":     func(v *account.AuthSession) { v.Kind = "redirect" },
		"expiry":   func(v *account.AuthSession) { v.ExpiresAt = v.ExpiresAt.Add(time.Hour) },
	} {
		other := original
		change(&other)
		if err := store.Update(ctx, other); !errors.Is(err, repository.ErrConflict) {
			t.Errorf("update changed %s: %v", name, err)
		}
	}
	if got, err := store.Get(ctx, original.ID, time.Now()); err != nil || got != original {
		t.Fatal("live session was overwritten")
	}
}
