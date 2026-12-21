package musereg

import (
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	redisruntime "github.com/chenyme/grok2api/backend/internal/infra/runtime/redis"
	"github.com/chenyme/grok2api/backend/internal/repository"
)

func TestRedisSessionStorageIsolation(t *testing.T) {
	address := os.Getenv("TEST_REDIS_ADDRESS")
	if address == "" {
		t.Skip("TEST_REDIS_ADDRESS is not configured")
	}
	db := 0
	if raw := os.Getenv("TEST_REDIS_DATABASE"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			t.Fatal("invalid test database")
		}
		db = n
	}
	ctx := t.Context()
	store, err := redisruntime.Open(ctx, redisruntime.Config{
		Address: address, Database: db,
		Username: os.Getenv("TEST_REDIS_USERNAME"), Password: os.Getenv("TEST_REDIS_PASSWORD"),
		KeyPrefix: "grok2api:test:muse-session:" + time.Now().UTC().Format("20060102150405.000000000") + ":",
	})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	service, session, payload := storageFixture(t, redisruntime.NewDeviceSessionStore(store))
	if err := service.createSession(ctx, session, payload); err != nil {
		t.Fatal(err)
	}
	defer service.sessions.Delete(ctx, session.ID)
	if err := service.sessions.Create(ctx, session); !errors.Is(err, repository.ErrConflict) {
		t.Fatal("duplicate creation did not fail closed")
	}
	other := session
	other.AdminID++
	if err := service.sessions.Update(ctx, other); !errors.Is(err, repository.ErrConflict) {
		t.Fatalf("foreign update returned %v", err)
	}
	other = session
	other.ExpiresAt = other.ExpiresAt.Add(time.Hour)
	if err := service.sessions.Update(ctx, other); !errors.Is(err, repository.ErrConflict) {
		t.Fatalf("expiry extension returned %v", err)
	}
	stale, before, err := service.loadSession(ctx, session.ID, session.AdminID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.Cancel(ctx, session.ID, session.AdminID); err != nil {
		t.Fatal(err)
	}
	before.Status = "confirming"
	if err := service.saveSession(ctx, stale, before); err == nil {
		t.Fatal("redis accepted stale session")
	}
	stored, err := service.sessions.Get(ctx, session.ID, service.now())
	if err != nil || !stored.ExpiresAt.Equal(session.ExpiresAt) {
		t.Fatal("lost expiry on update", err)
	}
	raw, err := service.cipher.Decrypt(stored.EncryptedState)
	if err != nil || strings.Contains(raw, "private-marker") {
		t.Fatal("cancelled session retained sensitive material", err)
	}
	view, err := service.Get(ctx, session.ID, session.AdminID)
	if err != nil || view.State != "cancelled" {
		t.Fatal("cancelled session was not readable by its owner", err)
	}
}
