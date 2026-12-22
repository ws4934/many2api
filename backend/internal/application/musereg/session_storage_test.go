package musereg

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	museregister "github.com/chenyme/grok2api/backend/internal/infra/provider/muse/register"
	"github.com/chenyme/grok2api/backend/internal/infra/runtime/memory"
	"github.com/chenyme/grok2api/backend/internal/infra/security"
	"github.com/chenyme/grok2api/backend/internal/repository"
)

func sessionTestCipher(t *testing.T) *security.Cipher {
	t.Helper()
	cipher, err := security.NewCipher("AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=")
	if err != nil {
		t.Fatal(err)
	}
	return cipher
}

func storageFixture(t *testing.T, store repository.DeviceSessionRepository) (*Service, account.AuthSession, *sessionPayload) {
	t.Helper()
	s := NewService(nil, nil, nil, nil, store, sessionTestCipher(t), Config{})
	session := account.AuthSession{
		ID: "fixture", AdminID: 19, Kind: sessionKind, Provider: account.ProviderMuse,
		ExpiresAt: time.Now().UTC().Add(time.Minute),
	}
	payload := &sessionPayload{Kind: "register", Status: "awaiting_otp", Reg: &museregister.RegistrationState{
		Email: "user@example.invalid", CSRFToken: "private-marker",
	}}
	return s, session, payload
}

func legacySession(t *testing.T, raw string) (*Service, account.AuthSession) {
	t.Helper()
	s, session, _ := storageFixture(t, memory.NewDeviceSessionStore())
	var err error
	session.EncryptedState, err = s.cipher.Encrypt(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.sessions.Create(t.Context(), session); err != nil {
		t.Fatal(err)
	}
	return s, session
}

func TestCreateSessionPersistsFirstWrite(t *testing.T) {
	ctx := t.Context()
	s, session, payload := storageFixture(t, memory.NewDeviceSessionStore())
	payload.Status = "auto_waiting"
	if err := s.createSession(ctx, session, payload); err != nil {
		t.Fatalf("createSession: %v", err)
	}
	loaded, loadedPayload, err := s.loadSession(ctx, session.ID, session.AdminID)
	if err != nil || loaded.ID != session.ID || loadedPayload.Status != "auto_waiting" {
		t.Fatalf("load new session: %v", err)
	}
	loadedPayload.Status = "confirming"
	if err := s.saveSession(ctx, loaded, loadedPayload); err != nil {
		t.Fatalf("update after create: %v", err)
	}
	_, updated, err := s.loadSession(ctx, session.ID, session.AdminID)
	if err != nil || updated.Status != "confirming" {
		t.Fatalf("updated session: %v", err)
	}
}

func TestSessionStorageBindsEncryptedPayload(t *testing.T) {
	ctx := t.Context()
	s, session, payload := storageFixture(t, memory.NewDeviceSessionStore())
	payload.Status = "cancelled"
	if err := s.createSession(ctx, session, payload); err != nil {
		t.Fatal(err)
	}
	stored, err := s.sessions.Get(ctx, session.ID, s.now())
	if err != nil {
		t.Fatal(err)
	}
	plain, err := s.cipher.Decrypt(stored.EncryptedState)
	if err != nil || strings.Contains(plain, "private-marker") || strings.Contains(stored.EncryptedState, "example.invalid") {
		t.Fatal("first write did not sanitize and encrypt the payload")
	}
	for _, change := range []func(*account.AuthSession){
		func(v *account.AuthSession) { v.AdminID++ },
		func(v *account.AuthSession) { v.ID = "another-session" },
		func(v *account.AuthSession) { v.ExpiresAt = v.ExpiresAt.Add(time.Hour) },
	} {
		swapped := stored
		change(&swapped)
		// A different session record happens to contain the same authentic ciphertext.
		s.sessions = memory.NewDeviceSessionStore()
		if err := s.sessions.Create(ctx, swapped); err != nil {
			t.Fatal(err)
		}
		if got, err := s.Get(ctx, swapped.ID, swapped.AdminID); !errors.Is(err, ErrSessionStorage) || got.Email != "" {
			t.Fatal("accepted ciphertext belonging to a different session")
		}
	}

	s, session = legacySession(t, `{"status":"done","reg":{"id":"other","email":"private-marker"}}`)
	if view, err := s.Get(ctx, session.ID, session.AdminID); err != ErrSessionStorage || view.Email != "" {
		t.Fatal("legacy session ID ignored before redaction")
	}
}

type unavailableStore struct{ *memory.DeviceSessionStore }

type capacityStore struct {
	*memory.DeviceSessionStore
	calls int
	err   error
}

func (s *capacityStore) ActiveTaskIDs(context.Context, []string, time.Time) ([]string, error) {
	s.calls++
	return []string{"live"}, s.err
}

func TestCapacityPrunesOnlyConfirmedStaleSessions(t *testing.T) {
	store := &capacityStore{DeviceSessionStore: memory.NewDeviceSessionStore(), err: ErrSessionStorage}
	s := NewService(nil, nil, nil, nil, store, nil, Config{MaxConcurrent: 2})
	s.active["live"], s.active["stale"] = struct{}{}, struct{}{}
	if err := s.reserveStart(t.Context()); err == nil || len(s.active) != 2 {
		t.Fatal("storage failure freed an occupied slot")
	}
	store.err = nil
	if err := s.reserveStart(t.Context()); err != nil || store.calls != 2 || len(s.active) != 1 {
		t.Fatal("capacity check did not use one projection per snapshot", err)
	}
	defer s.releaseStart()
	if _, ok := s.active["live"]; !ok {
		t.Fatal("live session lost")
	}
}

func (unavailableStore) Update(context.Context, account.AuthSession) error {
	return errors.New("offline")
}

func (unavailableStore) Create(context.Context, account.AuthSession) error {
	return errors.New("private-marker")
}

func TestSessionStorageFailsClosed(t *testing.T) {
	ctx := t.Context()
	s, session, payload := storageFixture(t, memory.NewDeviceSessionStore())
	payload.persistedStatus = payload.Status
	if err := s.saveSession(ctx, session, payload); err != ErrSessionNotFound {
		t.Fatalf("update of a missing record: %v", err)
	}
	if err := s.createSession(ctx, session, &sessionPayload{}); err != ErrNewSessionStorage {
		t.Fatal("invalid initial payload misclassified")
	}
	s.sessions = unavailableStore{memory.NewDeviceSessionStore()}
	if err := s.createSession(ctx, session, payload); err != ErrNewSessionStorage {
		t.Fatal("storage cause escaped initial write")
	}
	if _, err := s.Get(ctx, session.ID, session.AdminID); err != ErrSessionNotFound {
		t.Fatal("failed creation left a readable session")
	}
}

func TestSessionStorageExpiredUpdateRejected(t *testing.T) {
	ctx := t.Context()
	s, session, payload := storageFixture(t, memory.NewDeviceSessionStore())
	if err := s.createSession(ctx, session, payload); err != nil {
		t.Fatal(err)
	}
	s.now = func() time.Time { return session.ExpiresAt }
	if err := s.saveSession(ctx, session, payload); err != ErrSessionNotFound {
		t.Fatal("updated an expired session")
	}
	session.ID = "expired"
	if err := s.createSession(ctx, session, &sessionPayload{Reg: payload.Reg}); err != ErrNewSessionStorage {
		t.Fatal("created an expired session")
	}
}

func TestManualHandoffSurvivesRecoveryWithoutExtendingSession(t *testing.T) {
	for _, kind := range []string{"login", "rebind"} {
		t.Run(kind, func(t *testing.T) {
			ctx := t.Context()
			store := memory.NewDeviceSessionStore()
			s, session, p := storageFixture(t, store)
			p.Kind, p.Status, p.EmailProvider = kind, "auto_waiting", "omnimail"
			p.Deadline = s.now().Add(-time.Second)
			p.Baseline = map[string]struct{}{"old-message": {}}
			if err := s.createSession(ctx, session, p); err != nil {
				t.Fatal(err)
			}
			s.resumeMailbox(ctx, session, p)
			other := NewService(nil, nil, nil, nil, store, s.cipher, Config{})
			v, err := other.Get(ctx, session.ID, session.AdminID)
			if err != nil || v.State != "awaiting_otp" || !v.ManualFallback || !v.ExpiresAt.Equal(session.ExpiresAt) {
				t.Fatal(v.State, err)
			}
			if _, err := other.Cancel(ctx, session.ID, session.AdminID); err != nil {
				t.Fatal(err)
			}
			s.endPolling(session.ID, session.AdminID, p.revision, "otp_timeout")
			v, err = s.Get(ctx, session.ID, session.AdminID)
			if err != nil || v.State != "cancelled" || v.ManualFallback {
				t.Fatal("cancelled session revived", err)
			}
		})
	}
}
