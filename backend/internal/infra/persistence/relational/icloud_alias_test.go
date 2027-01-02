package relational

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/domain/emailpool"
	"github.com/chenyme/grok2api/backend/internal/repository"
	"github.com/google/uuid"
)

func clearAliases(t *testing.T, db *Database) {
	t.Helper()
	wipe := func() { db.db.Where("kind=?", emailpool.KindICloud).Delete(&emailPoolEntryModel{}) }
	wipe()
	t.Cleanup(wipe)
}

func TestICloudAliasLeaseOutcomes(t *testing.T) {
	accountStateDatabases(t, func(t *testing.T, db *Database) {
		clearAliases(t, db)
		ctx := t.Context()
		pool := NewEmailPoolRepository(db)
		names := []string{"a@icloud.com", "b@icloud.com", "c@icloud.com"}
		if got, err := pool.SyncICloudAliases(ctx, names); err != nil || got.Added != 3 || got.Available != 3 {
			t.Fatalf("sync = %+v err=%v", got, err)
		}
		claim := func(owner string) string {
			t.Helper()
			email, err := pool.ClaimICloudAlias(ctx, owner)
			if err != nil {
				t.Fatal(err)
			}
			if err := pool.ProtectReservation(ctx, owner, time.Now().UTC().Add(time.Hour)); err != nil {
				t.Fatal(err)
			}
			return email
		}
		registered, uncertain, released := claim("ok"), claim("uncertain"), claim("early")
		if err := pool.SettleReservation(ctx, "ok", emailpool.Bound, 7, ""); err != nil {
			t.Fatal(err)
		}
		if err := pool.SettleReservation(ctx, "uncertain", emailpool.Review, 0, "registration_incomplete"); err != nil {
			t.Fatal(err)
		}
		if err := pool.SettleReservation(ctx, "early", emailpool.Available, 0, ""); err != nil {
			t.Fatal(err)
		}
		// The Muse sweep must not return finished registrations to the queue.
		if err := pool.ExpireReservations(ctx, time.Now().UTC().Add(24*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if email := claim("next"); email != released {
			t.Fatalf("claimed %s, want %s (registered %s, uncertain %s)", email, released, registered, uncertain)
		}
		if _, err := pool.ClaimICloudAlias(ctx, "none"); !errors.Is(err, repository.ErrNotFound) {
			t.Fatalf("exhausted pool: %v", err)
		}
		// An interrupted task keeps its address out of the queue as well.
		if err := pool.ExpireReservations(ctx, time.Now().UTC().Add(24*time.Hour)); err != nil {
			t.Fatal(err)
		}
		if got, err := pool.ICloudAliasCounts(ctx); err != nil || got != (emailpool.AliasCounts{Used: 3, Review: 2}) {
			t.Fatalf("counts = %+v err=%v", got, err)
		}
	})
}

func TestConcurrentICloudClaimsAreDistinct(t *testing.T) {
	accountStateDatabases(t, func(t *testing.T, db *Database) {
		clearAliases(t, db)
		pool := NewEmailPoolRepository(db)
		var names []string
		for range 8 {
			names = append(names, uuid.NewString()+"@icloud.com")
		}
		if _, err := pool.SyncICloudAliases(t.Context(), names); err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		results := make(chan string, len(names))
		for range names {
			wg.Go(func() {
				email, err := pool.ClaimICloudAlias(t.Context(), uuid.NewString())
				if err != nil {
					t.Error(err)
					return
				}
				results <- email
			})
		}
		wg.Wait()
		close(results)
		seen := map[string]bool{}
		for email := range results {
			if seen[email] {
				t.Fatalf("%s claimed twice", email)
			}
			seen[email] = true
		}
	})
}

func TestSyncICloudAliasesBackfillsAndPrunes(t *testing.T) {
	accountStateDatabases(t, func(t *testing.T, db *Database) {
		clearAliases(t, db)
		ctx := t.Context()
		pool := NewEmailPoolRepository(db)
		id := uuid.NewString()
		done, saved, failed, gone, kept := "done-"+id+"@icloud.com", "saved-"+id+"@icloud.com", "failed-"+id+"@icloud.com", "gone-"+id+"@icloud.com", "kept-"+id+"@icloud.com"
		if _, err := pool.SyncICloudAliases(ctx, []string{gone, kept}); err != nil {
			t.Fatal(err)
		}
		if err := pool.MarkEmailPoolUsed(ctx, emailpool.KindICloud, "omnimail", kept, "", "rebind:x"); err != nil {
			t.Fatal(err)
		}
		tasks := NewChatGPTTaskStore(db)
		now := time.Now().UTC()
		for _, task := range []repository.ChatGPTTaskRecord{
			{ID: "d-" + id, State: "done", Email: strings.ToUpper(done), AccountID: 41, CreatedAt: now, UpdatedAt: now},
			{ID: "f-" + id, State: "failed", Email: failed, CreatedAt: now, UpdatedAt: now},
		} {
			if err := tasks.Upsert(ctx, task); err != nil {
				t.Fatal(err)
			}
		}
		defer db.db.Where("id LIKE ?", "%"+id).Delete(&chatgptTaskModel{})
		created, _, err := NewAccountRepository(db).UpsertByIdentity(ctx, account.Credential{
			Provider: account.ProviderChatGPT, AuthType: account.AuthTypeOAuth, Name: "alias", Email: saved, SourceKey: id, UserID: id,
			EncryptedAccessToken: testEncryptedToken, Enabled: true, AuthStatus: account.AuthStatusActive,
		})
		if err != nil {
			t.Fatal(err)
		}
		got, err := pool.SyncICloudAliases(ctx, []string{done, saved, failed, " " + strings.ToUpper(failed)})
		want := emailpool.AliasSync{Added: 3, Removed: 1, AliasCounts: emailpool.AliasCounts{Available: 1, Used: 3}}
		if err != nil || got != want {
			t.Fatalf("sync = %+v, want %+v, err=%v", got, want, err)
		}
		entries, err := pool.ListEmailPool(ctx, emailpool.KindICloud)
		if err != nil {
			t.Fatal(err)
		}
		owners := map[string]uint64{}
		for _, entry := range entries {
			owners[entry.Email] = entry.AccountID
		}
		if owners[done] != 41 || owners[saved] != created.ID {
			t.Fatalf("owners = %v", owners)
		}
		if email, err := pool.ClaimICloudAlias(ctx, "next"); err != nil || email != failed {
			t.Fatalf("claimed %q err=%v", email, err)
		}
	})
}
