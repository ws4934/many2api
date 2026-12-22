package relational

import (
	"testing"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/repository"
)

func TestMuseAccessBackfillAndFilters(t *testing.T) {
	db := openTestDatabase(t)
	repo := NewAccountRepository(db)
	ctx := t.Context()
	for _, c := range []struct{ key, usedFor, reason, record, want string }{
		{"legacy", "register:legacy", "", "waitlist", "waitlist"},
		{"login", "login", "", "", "success"},
		{"new", "register:new", "", "success", "success"},
		{"changed", "register:changed", "face", "success", "face"},
		{"unrelated", "register:new", "", "", ""},
		{"conflict", "login", "", "", ""},
		{"secondary", "login", "waitlist", "", ""},
		{"unknown", "login", "interrupted", "", ""},
		{"restricted", "", "", "", "blocked"},
	} {
		email := c.key + "@example.org"
		saved, _, err := repo.UpsertByIdentity(ctx, account.Credential{Provider: account.ProviderMuse, AuthType: account.AuthTypeOAuth, Email: email, Name: c.key, SourceKey: c.key, EncryptedAccessToken: testEncryptedToken, EncryptedRefreshToken: testEncryptedToken, EncryptedState: "fixture", Enabled: true, AuthStatus: account.AuthStatusActive})
		if err != nil || saved.MuseAccess != "" {
			t.Fatal(c.key, "import", err)
		}
		if c.key == "secondary" {
			email = "old@example.org"
		}
		if err := db.db.Create(&emailPoolEntryModel{Kind: "gmail", Email: email, AccountID: saved.ID, Status: "used", Health: "bound", UsedFor: c.usedFor, LastError: c.reason}).Error; err != nil {
			t.Fatal(err)
		}
		if c.record != "" {
			if err := db.db.Create(&museRegistrationRecordModel{ID: c.key, AccountID: saved.ID, Result: c.record}).Error; err != nil {
				t.Fatal(err)
			}
		}
		if c.key == "conflict" {
			if err := db.db.Create(&emailPoolEntryModel{Kind: "domain", Email: email, AccountID: saved.ID, Status: "used", Health: "bound", LastError: "age"}).Error; err != nil {
				t.Fatal(err)
			}
		}
		if c.key == "restricted" {
			if err := recordMuseAccess(db.db, account.MuseAccessDecision{Expected: saved, Result: "blocked"}, 0, ""); err != nil {
				t.Fatal(err)
			}
		}
		if err := backfillMuseAccess(db.db); err != nil {
			t.Fatal(err)
		}
		a, err := repo.Get(ctx, saved.ID)
		if err != nil || a.MuseAccess != c.want || a.AuthStatus != account.AuthStatusActive {
			t.Fatalf("%s access=%q auth=%q: %v", c.key, a.MuseAccess, a.AuthStatus, err)
		}
	}
	for filter, count := range map[string]int64{"museGranted": 2, "museWaitlist": 1, "museVerification": 1, "museBlocked": 1, "museUnchecked": 4} {
		rows, n, err := repo.List(ctx, repository.AccountListQuery{Page: repository.PageQuery{Limit: 1}, Filter: repository.AccountListFilter{Provider: "muse", Status: filter}})
		if err != nil || len(rows) != 1 || n != count {
			t.Fatalf("%s count=%d: %v", filter, n, err)
		}
	}
}

func TestMuseAccessRejectsSupersededObservations(t *testing.T) {
	db := openTestDatabase(t)
	ctx := t.Context()
	repo := NewAccountRepository(db)
	c, _, err := repo.UpsertByIdentity(ctx, account.Credential{Provider: account.ProviderMuse, AuthType: account.AuthTypeOAuth, Email: "one@example.org", Name: "fixture", SourceKey: "fixture", EncryptedAccessToken: testEncryptedToken, EncryptedRefreshToken: testEncryptedToken, EncryptedState: "fixture", Enabled: true, AuthStatus: account.AuthStatusActive})
	if err != nil {
		t.Fatal(err)
	}
	d := account.MuseAccessDecision{Expected: c, Result: "waitlist"}
	if err := recordMuseAccess(db.db, d, 0, ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := repo.UpsertByIdentity(ctx, c); err != nil {
		t.Fatal(err)
	}
	a, err := repo.Get(ctx, c.ID)
	if err != nil || a.MuseAccess != "waitlist" {
		t.Fatal("import cleared decision", err)
	}
	if err := grantMuseAccess(db.db, c.ID); err != nil {
		t.Fatal(err)
	}
	if err := recordMuseAccess(db.db, d, 91, "stale-reservation"); err != nil {
		t.Fatal(err)
	}
	d.Expected.Email = "retained@example.org"
	if err := recordMuseAccess(db.db, d, 0, ""); err != nil {
		t.Fatal(err)
	}
	d.Expected.Email = c.Email
	d.Expected.EncryptedState = "obsolete"
	if err := recordMuseAccess(db.db, d, 0, ""); err != nil {
		t.Fatal(err)
	}
	if err := backfillMuseAccess(db.db); err != nil {
		t.Fatal(err)
	}
	after, err := repo.Get(ctx, c.ID)
	if err != nil || after.MuseAccess != "success" {
		t.Fatal("stale observation replaced a verified grant", err)
	}
}
