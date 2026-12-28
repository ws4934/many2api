package relational

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/domain/emailpool"
	"github.com/chenyme/grok2api/backend/internal/repository"
	"github.com/google/uuid"
)

func TestEmailInventorySeparatesUsageAndLocalStorage(t *testing.T) {
	db := openTestDatabase(t)
	rows := []emailPoolEntryModel{
		{Kind: emailpool.KindGmail, Email: "one@example.test", Status: emailpool.StatusUsed},
		{Kind: emailpool.KindGmail, Email: "two@example.test", Status: emailpool.StatusUnused, Metadata: emailpool.CredentialPrefix + "synthetic"},
		{Kind: emailpool.KindDomain, Email: "three@example.test", Status: emailpool.StatusUsed, Metadata: "{}"},
	}
	if err := db.db.Create(&rows).Error; err != nil {
		t.Fatal(err)
	}
	got, err := NewEmailPoolRepository(db).EmailInventory(t.Context())
	if err != nil || len(got) != 2 || got[0] != (emailpool.Inventory{Kind: emailpool.KindDomain, Total: 1, Used: 1}) ||
		got[1] != (emailpool.Inventory{Kind: emailpool.KindGmail, Total: 2, Used: 1, Stored: 1}) {
		t.Fatalf("counts: %+v, err=%v", got, err)
	}
}

func TestPoolSummaryPages(t *testing.T) {
	accountStateDatabases(t, func(t *testing.T, db *Database) {
		ctx := t.Context()
		pool := NewEmailPoolRepository(db)
		prefix := uuid.NewString()
		future := time.Now().UTC().Add(time.Hour)
		rows := []emailPoolEntryModel{
			{Email: prefix + "_a", Metadata: "enc:one"},
			{Email: prefix + "xa", Metadata: "enc:two", Disabled: true},
			{Email: prefix + "b", Metadata: "enc:three", Status: emailpool.StatusUsed},
			{Email: prefix + "c", Metadata: "enc:four", Health: emailpool.Invalid},
			{Email: prefix + "d", Metadata: "enc:five", RetryAt: &future},
			{Email: prefix + "e", Metadata: "enc:"},
			{Email: prefix + "f", Metadata: "enc:six"},
			{Email: prefix + "g", Kind: emailpool.KindICloudRelay},
		}
		for i := range rows {
			rows[i].Email += "@example.test"
			if rows[i].Kind == "" {
				rows[i].Kind = emailpool.KindGmail
			}
		}
		if err := db.db.Create(&rows).Error; err != nil {
			t.Fatal(err)
		}
		defer db.db.Where("email LIKE ?", prefix+"%").Delete(&emailPoolEntryModel{})
		q := repository.EmailPoolQuery{Search: strings.ToUpper(prefix) + "_A", Limit: 20}
		list, total, err := pool.QueryEmailPool(ctx, q)
		if err != nil || total != 1 || len(list) != 1 || !list[0].HasCredential || list[0].Metadata != "" || list[0].ID != rows[0].ID {
			t.Fatal("literal search and projection", err)
		}
		q.Search = prefix
		list, total, err = pool.QueryEmailPool(ctx, q)
		if err != nil || total != 7 || len(list) != 7 || list[5].HasCredential {
			t.Fatal("summary filter", err)
		}
		q.AvailableOnly, q.Limit, q.Offset = true, 1, 1
		list, total, err = pool.QueryEmailPool(ctx, q)
		if err != nil || total != 2 || len(list) != 1 || list[0].ID != rows[6].ID || list[0].Metadata != "" || list[0].Kind != "" {
			t.Fatal("available page", err)
		}
		q.Offset, q.ID = 0, rows[1].ID
		list, total, err = pool.QueryEmailPool(ctx, q)
		if err != nil || total != 0 || len(list) != 0 {
			t.Fatal("disabled selection accepted", err)
		}
	})
}

func TestEmailPoolCannotOverwriteClaim(t *testing.T) {
	ctx := t.Context()
	pool := NewEmailPoolRepository(openTestDatabase(t))
	if err := pool.MarkEmailPoolUsed(ctx, emailpool.KindICloud, "test", "a@example.com", "", "first"); err != nil {
		t.Fatal(err)
	}
	if err := pool.MarkEmailPoolUsed(ctx, emailpool.KindICloud, "test", "A@example.com", "", "second"); !errors.Is(err, repository.ErrConflict) {
		t.Fatal("claim not rejected", err)
	}
	items, err := pool.ListEmailPool(ctx, emailpool.KindICloud)
	if err != nil || len(items) != 1 || items[0].UsedFor != "first" {
		t.Fatal("conflicting claim changed existing row", err)
	}
	if err := pool.ReleaseEmailPool(ctx, emailpool.KindICloud, "a@example.com"); err != nil {
		t.Fatal(err)
	}
	if err := pool.MarkEmailPoolUsed(ctx, emailpool.KindICloud, "test", "a@example.com", "", "third"); err != nil {
		t.Fatal(err)
	}
}

func TestMuseImportMergeIsolation(t *testing.T) {
	accountStateDatabases(t, func(t *testing.T, db *Database) {
		ctx := t.Context()
		repo := NewAccountRepository(db)
		key := uuid.NewString()
		original := account.Credential{
			Provider: account.ProviderMuse, AuthType: account.AuthTypeOAuth, Email: key + "@example.test",
			Name: "fixture", SourceKey: key, EncryptedAccessToken: testEncryptedToken,
			EncryptedState: "sealed-current", AuthStatus: account.AuthStatusActive,
		}
		created, _, err := repo.UpsertByIdentity(ctx, original)
		if err != nil {
			t.Fatal(err)
		}
		update := original
		update.SourceKey = "different-" + key
		update.EncryptedAccessToken = "changed"
		calls := 0
		merge := func(email, sealed string) (string, string, error) {
			calls++
			if email != original.Email || sealed != original.EncryptedState {
				t.Fatal("wrong state snapshot")
			}
			return email, "sealed-merged", nil
		}
		if _, err := repo.UpsertMuseImport(ctx, update, merge); !errors.Is(err, repository.ErrConflict) || calls != 0 {
			t.Fatal("email-only match inherited session state", err)
		}
		update.SourceKey = original.SourceKey
		update.UserID = "resolved-" + key
		badState := errors.New("cannot open state")
		if _, err := repo.UpsertMuseImport(ctx, update, func(string, string) (string, string, error) { return "", "", badState }); !errors.Is(err, badState) {
			t.Fatal("merge error ignored", err)
		}
		got, err := repo.GetRegistrationCredential(ctx, created.ID)
		if err != nil || got.EncryptedAccessToken != original.EncryptedAccessToken || got.EncryptedState != original.EncryptedState || got.UserID != "" {
			t.Fatal("failed merge changed credentials", err)
		}
		saved, err := repo.UpsertMuseImport(ctx, update, merge)
		if err != nil || saved.Created || saved.ID != created.ID || calls != 1 {
			t.Fatal("same session not merged", err)
		}
		got, err = repo.GetRegistrationCredential(ctx, created.ID)
		if err != nil || got.EncryptedState != "sealed-merged" || got.EncryptedAccessToken != update.EncryptedAccessToken || got.UserID != update.UserID {
			t.Fatal("updated session and state were not committed together", err)
		}
	})
}

func TestStaleAccountStateRollsBackEmail(t *testing.T) {
	ctx := t.Context()
	repo := NewAccountRepository(openTestDatabase(t))
	prev, _, err := repo.UpsertByIdentity(ctx, account.Credential{
		Provider: account.ProviderMuse, AuthType: account.AuthTypeOAuth, Email: "a@example.com", Name: "test", SourceKey: "test",
		EncryptedAccessToken: testEncryptedToken, Enabled: true, AuthStatus: account.AuthStatusActive,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.UpdateEmailAndCredentialState(ctx, prev, prev.Email, "new-state"); err != nil {
		t.Fatal(err)
	}
	if err := repo.UpdateEmailAndCredentialState(ctx, prev, "b@example.com", "stale"); !errors.Is(err, repository.ErrConflict) {
		t.Fatal("stale write not rejected", err)
	}
	after, err := repo.Get(ctx, prev.ID)
	if err != nil || after.Email != prev.Email || after.EncryptedState != "new-state" {
		t.Fatal("concurrent state overwritten", err)
	}
}

func TestUpdateCredentialSessionKeepsAccountAndRefreshesTokens(t *testing.T) {
	ctx := t.Context()
	repo := NewAccountRepository(openTestDatabase(t))
	prev, _, err := repo.UpsertByIdentity(ctx, account.Credential{
		Provider: account.ProviderMuse, AuthType: account.AuthTypeOAuth, Email: "a@example.com", Name: "test",
		SourceKey: "test", EncryptedAccessToken: testEncryptedToken, EncryptedRefreshToken: testEncryptedToken,
		EncryptedState: "old-state", Enabled: true, AuthStatus: account.AuthStatusReauthRequired,
	})
	if err != nil {
		t.Fatal(err)
	}
	expires := time.Now().UTC().Add(24 * time.Hour)
	if err := repo.UpdateCredentialSession(ctx, prev, "new-access", "new-refresh", expires, "new-state"); err != nil {
		t.Fatal(err)
	}
	after, err := repo.Get(ctx, prev.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.ID != prev.ID || after.Email != prev.Email || after.AuthStatus != account.AuthStatusActive ||
		after.EncryptedAccessToken != "new-access" || after.EncryptedRefreshToken != "new-refresh" || after.EncryptedState != "new-state" {
		t.Fatalf("updated credential = %#v", after)
	}
	if err := repo.UpdateCredentialSession(ctx, prev, "stale-access", "stale-refresh", expires, "stale-state"); !errors.Is(err, repository.ErrConflict) {
		t.Fatalf("stale update err = %v", err)
	}
	unchanged, _ := repo.Get(ctx, prev.ID)
	if unchanged.EncryptedState != "new-state" || unchanged.EncryptedAccessToken != "new-access" {
		t.Fatalf("stale update mutated credential: %#v", unchanged)
	}
}

func TestEmailPoolReleaseByEmailAndDelete(t *testing.T) {
	ctx := t.Context()
	pool := NewEmailPoolRepository(openTestDatabase(t))
	if err := pool.AddEmailPoolEntry(ctx, emailpool.Entry{Kind: emailpool.KindGmail, Provider: "gmail", Email: "A@example.com", Domain: "example.com", Metadata: "enc:secret"}); err != nil {
		t.Fatal(err)
	}
	if err := pool.MarkEmailPoolUsed(ctx, emailpool.KindGmail, "gmail", "a@example.com", "example.com", "batch:1"); err != nil {
		t.Fatal(err)
	}
	entries, err := pool.ListEmailPool(ctx, emailpool.KindGmail)
	if err != nil || len(entries) != 1 || entries[0].Status != emailpool.StatusUsed || entries[0].Metadata != "enc:secret" {
		t.Fatalf("after claim = %#v err=%v", entries, err)
	}
	if err := pool.ReleaseEmailPoolByEmail(ctx, "A@example.com"); err != nil {
		t.Fatal(err)
	}
	entries, _ = pool.ListEmailPool(ctx, emailpool.KindGmail)
	if len(entries) != 1 || entries[0].Status != emailpool.StatusUnused || entries[0].UsedAt != nil || entries[0].UsedFor != "" {
		t.Fatalf("after release = %#v", entries)
	}
	if err := pool.DeleteEmailPoolEntry(ctx, entries[0].ID); err != nil {
		t.Fatal(err)
	}
	entries, _ = pool.ListEmailPool(ctx, emailpool.KindGmail)
	if len(entries) != 0 {
		t.Fatalf("after delete = %#v", entries)
	}
}

func TestClaimRegistrationEmail(t *testing.T) {
	ctx := t.Context()
	pool := NewEmailPoolRepository(openTestDatabase(t))
	for _, entry := range []emailpool.Entry{
		{Email: "missing@gmail.com", Kind: emailpool.KindGmail},
		{Email: "first@gmail.com", Kind: emailpool.KindGmail, Metadata: "enc:first"},
		{Email: "second@gmail.com", Kind: emailpool.KindGmail, Metadata: "enc:second"},
	} {
		if err := pool.AddEmailPoolEntry(ctx, entry); err != nil {
			t.Fatal(err)
		}
	}
	first, err := pool.ClaimRegistrationEmail(ctx, emailpool.KindGmail, 0, "register:1")
	if err != nil || first.Email != "first@gmail.com" || first.Metadata != "enc:first" || first.Status != "used" {
		t.Fatalf("wrong first eligible address: %s %v", first.Email, err)
	}
	if err := pool.MarkEmailPoolUsed(ctx, first.Kind, "gmail", first.Email, "", "batch:1"); !errors.Is(err, repository.ErrConflict) {
		t.Fatal("batch reused an in-flight registration", err)
	}
	if err := pool.ReleaseRegistrationEmail(ctx, first.ID, "register:other"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.ClaimRegistrationEmail(ctx, first.Kind, first.ID, "register:2"); !errors.Is(err, repository.ErrNotFound) {
		t.Fatal("wrong session released email or fixed selection fell back", err)
	}
	second, err := pool.ClaimRegistrationEmail(ctx, first.Kind, 0, "register:2")
	if err != nil || second.Email != "second@gmail.com" {
		t.Fatal("did not skip unavailable address", err)
	}
}

func TestMuseDurableTasksAndEmailClaims(t *testing.T) {
	accountStateDatabases(t, func(t *testing.T, db *Database) {
		ctx := t.Context()
		now := time.Now().UTC().Truncate(time.Microsecond)
		id := uuid.NewString()
		store := NewMuseTaskStore(db)
		session := account.AuthSession{ID: id, AdminID: 829, Kind: "muse_register", Provider: account.ProviderMuse, ExpiresAt: now.Add(time.Hour), EncryptedState: "fixture", TaskType: "register"}
		if err := store.Create(ctx, session); err != nil {
			t.Fatal(err)
		}
		defer store.Delete(ctx, id)
		if live, err := store.ActiveTaskIDs(ctx, []string{id, "missing"}, now); err != nil || len(live) != 1 || live[0] != id {
			t.Fatal("active task projection", err)
		}
		if live, err := store.ActiveTaskIDs(ctx, []string{id}, session.ExpiresAt); err != nil || len(live) != 0 {
			t.Fatal("expired session counted", err)
		}
		if err := store.Create(ctx, session); !errors.Is(err, repository.ErrConflict) {
			t.Fatal("duplicate task accepted", err)
		}
		tasks, err := store.Due(ctx, now.Add(2*time.Minute), nil)
		if err != nil || len(tasks) != 1 || tasks[0].ID != id {
			t.Fatal("unable to recover stale task", err)
		}
		record, err := store.Get(ctx, id, now)
		if err != nil || !record.SameBinding(session) {
			t.Fatal("binding changed", err)
		}
		record.EncryptedState = "second"
		if err := store.Update(ctx, record); err != nil {
			t.Fatal(err)
		}
		if err := store.Update(ctx, session); !errors.Is(err, repository.ErrConflict) {
			t.Fatal("stale write", err)
		}
		pool := NewEmailPoolRepository(db)
		owner := "register:" + id
		values := []emailpool.Entry{{Email: id + "@gmail.com", Provider: "gmail", Domain: "gmail.com", Metadata: "enc:one"}}
		items, count, err := pool.ImportGmail(ctx, values, true)
		if err != nil || count != 1 || len(items) != 1 || items[0].Metadata != "" {
			t.Fatal("import", err)
		}
		mailbox := items[0].ID
		candidates, err := pool.AvailableGmail(ctx, 20)
		if err != nil || len(candidates) == 0 || candidates[0].Metadata != "" {
			t.Fatal("batch projection must omit credentials", err)
		}
		entry, err := pool.ClaimRegistrationEmail(ctx, "gmail", mailbox, owner)
		if err != nil || entry.Metadata != "enc:one" || entry.State(now) != emailpool.Reserved {
			t.Fatal("claim", err)
		}
		if _, _, err = pool.ImportGmail(ctx, values, true); !errors.Is(err, repository.ErrConflict) {
			t.Fatal("overwrote live reservation", err)
		}
		if err = pool.ProtectReservation(ctx, owner, now.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		repo := NewAccountRepository(db)
		value := account.Credential{Provider: account.ProviderMuse, AuthType: account.AuthTypeOAuth, Email: entry.Email, Name: "test", UserID: id, SourceKey: id, EncryptedAccessToken: testEncryptedToken, EncryptedRefreshToken: testEncryptedToken, EncryptedState: "old"}
		if _, err := repo.CreateMuseRegistration(ctx, value, owner+"-stale"); err == nil {
			t.Fatal("wrong owner created account")
		}
		commit := account.MuseRegistrationCommit{TaskID: id, AdminID: session.AdminID, GroupID: "direct", Result: "success", At: now}
		// A missing record must roll the account and mailbox binding back as well.
		if _, err := repo.CommitMuseRegistration(ctx, value, owner, commit); err == nil {
			t.Fatal("missing record accepted")
		}
		if err := store.CreateRecords(ctx, []account.MuseRegistrationRecord{{ID: id, AdminID: session.AdminID, Status: "running", Timeline: "[]", ExpiresAt: session.ExpiresAt}}); err != nil {
			t.Fatal(err)
		}
		for _, result := range []string{"waitlist", "age", "face", "checkpoint", "failed", ""} {
			rejected := commit
			rejected.Result = result
			if _, err := repo.CommitMuseRegistration(ctx, value, owner, rejected); !errors.Is(err, repository.ErrConflict) {
				t.Fatalf("allowed non-product registration %q: %v", result, err)
			}
		}
		accountID, err := repo.CommitMuseRegistration(ctx, value, owner, commit)
		if err != nil {
			t.Fatal(err)
		}
		saved, err := store.GetRecord(ctx, session.AdminID, id)
		if err != nil || saved.Result != "success" || saved.AccountID != accountID {
			t.Fatal(saved.Result, err)
		}
		value.EncryptedState = "overwritten"
		if _, err := repo.CreateMuseRegistration(ctx, value, owner); err == nil {
			t.Fatal("duplicate login accepted")
		}
		expected, err := repo.GetRegistrationCredential(ctx, accountID)
		if err != nil || expected.EncryptedState != "old" || expected.EncryptedRefreshToken != testEncryptedToken || expected.EncryptedAccessToken != testEncryptedToken || expected.UserID != id {
			t.Fatal("credential replaced")
		}
		if err := pool.ReleaseEmailPoolByID(ctx, mailbox); err == nil {
			t.Fatal("bound email released")
		}
		next := id + "@example.org"
		if err := pool.MarkEmailPoolUsed(ctx, emailpool.KindDomain, "omnimail", next, "example.org", "rebind:"+id); err != nil {
			t.Fatal(err)
		}
		if err := pool.ProtectReservation(ctx, "rebind:"+id, now.Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		commitChange := account.MuseBindingCommit{OldEmail: entry.Email, NewEmail: next, Owner: "rebind:" + id, EncryptedState: "new", EncryptedPrimary: "rotated", EncryptedRefresh: "rotated-refresh", ExpiresAt: now.Add(time.Hour)}
		stale := expected
		stale.EncryptedAccessToken = "stale"
		if err := repo.CommitMuseBinding(ctx, stale, commitChange); !errors.Is(err, repository.ErrConflict) {
			t.Fatal("stale credentials replaced", err)
		}
		after, err := repo.Get(ctx, accountID)
		if err != nil || after.Email != entry.Email || after.EncryptedState != "old" {
			t.Fatal("non-atomic rollback", err)
		}
		if err := repo.CommitMuseBinding(ctx, expected, commitChange); err != nil {
			t.Fatal(err)
		}
		after, err = repo.Get(ctx, accountID)
		if err != nil || after.Email != next || after.EncryptedAccessToken != "rotated" || after.EncryptedRefreshToken != "rotated-refresh" || after.EncryptedState != "new" || !after.ExpiresAt.Equal(commitChange.ExpiresAt) {
			t.Fatal("missing binding or cookie update", err)
		}
		row, err := pool.GetPoolEntry(ctx, mailbox)
		if err != nil || row.State(now) != emailpool.Available {
			t.Fatal("old address still bound", err)
		}
		if err := pool.SetPoolDisabled(ctx, mailbox, true); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.ClaimRegistrationEmail(ctx, "gmail", mailbox, "second"); !errors.Is(err, repository.ErrNotFound) {
			t.Fatal("disabled address available", err)
		}
	})
}

func TestMuseRegistrationHistory(t *testing.T) {
	accountStateDatabases(t, func(t *testing.T, db *Database) {
		ctx := t.Context()
		store := NewMuseTaskStore(db)
		_, before, err := store.RegistrationHistory(ctx)
		if err != nil {
			t.Fatal(err)
		}
		group := uuid.NewString()[:12]
		now := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
		sample := account.MuseRegistrationSample{GroupID: group, GroupName: "example", FinishedAt: now, Outcome: account.MuseProduct}
		var oldest string
		for i := 0; i < 34; i++ {
			sample.TaskID = uuid.NewString()
			if i == 0 {
				oldest = sample.TaskID
			}
			if i == 33 {
				sample.Outcome = account.MuseWaitlist
			}
			if err := store.RecordRegistration(ctx, sample); err != nil {
				t.Fatal(err)
			}
		}
		sample.Outcome = account.MuseFail
		if err := store.RecordRegistration(ctx, sample); err != nil {
			t.Fatal(err)
		}
		// A replay after archival must neither change the counters nor return
		// the old task to the visible window, even with a new outcome/time.
		sample.TaskID = oldest
		sample.FinishedAt = now.Add(time.Hour)
		if err := NewMuseTaskStore(db).RecordRegistration(ctx, sample); err != nil {
			t.Fatal(err)
		}
		rows, counts, err := NewMuseTaskStore(db).RegistrationHistory(ctx)
		if err != nil {
			t.Fatal(err)
		}
		found := 0
		for _, row := range rows {
			if row.GroupID != group {
				continue
			}
			if found == 0 && row.Outcome != account.MuseWaitlist {
				t.Fatal("tie-break or duplicate handling failed")
			}
			if row.TaskID != "" {
				t.Fatal("read should not include private task IDs")
			}
			found++
		}
		if counts[account.MuseProduct]-before[account.MuseProduct] != 33 || counts[account.MuseWaitlist]-before[account.MuseWaitlist] != 1 || counts[account.MuseFail] != before[account.MuseFail] {
			t.Fatalf("cumulative outcomes incorrect after rotation, replay and reopen: before=%v after=%v", before, counts)
		}
		if found != 30 {
			t.Fatal("history lost or unbounded", found)
		}
	})
}

func TestMuseRecordIsolationAndRetention(t *testing.T) {
	accountStateDatabases(t, func(t *testing.T, db *Database) {
		ctx := t.Context()
		now := time.Now().UTC().Truncate(time.Microsecond)
		store := NewMuseTaskStore(db)
		first, second, third := uuid.NewString(), uuid.NewString(), uuid.NewString()
		rows := []account.MuseRegistrationRecord{}
		for i, id := range []string{first, second, third} {
			admin := uint64(42)
			if i == 2 {
				admin++
			}
			rows = append(rows, account.MuseRegistrationRecord{ID: id, AdminID: admin, EncryptedEmail: "sealed", Status: "queued", Timeline: "[]", ExpiresAt: now.Add(time.Hour), CreatedAt: now})
		}
		if err := store.CreateRecords(ctx, rows); err != nil {
			t.Fatal(err)
		}
		if err := store.UpdateRecord(ctx, 42, first, account.MuseRecordUpdate{
			Earlier: []account.MuseRecordEvent{{Step: "home", At: now}, {Step: "home", At: now}, {Step: "auth_ready", At: now}},
			Event:   account.MuseRecordEvent{Step: "saved", At: now}, Result: "success", AccountID: 203,
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.UpdateRecord(ctx, 42, first, account.MuseRecordUpdate{Event: account.MuseRecordEvent{Step: "rebind_failed", At: now.Add(time.Second)}, Finish: true, ErrorCode: "followup_failed"}); err != nil {
			t.Fatal(err)
		}
		s := NewMuseTaskStore(db)
		got, err := s.GetRecord(ctx, 42, first)
		if err != nil || got.Status != "success" || got.AccountID != 203 || got.FinishedAt == nil || !strings.Contains(got.Timeline, "rebind_failed") {
			t.Fatal(got, err)
		}
		if strings.Count(got.Timeline, `"home"`) != 1 || !strings.Contains(got.Timeline, `"auth_ready"`) {
			t.Fatal("ordinary steps lost or duplicated")
		}
		if n, err := s.ClearFinishedRecords(ctx, 42); err != nil || n != 1 {
			t.Fatal(n, err)
		}
		active, n, err := s.ListRecords(ctx, 42, "", 1, 20)
		if err != nil || n != 1 || active[0].ID != second || active[0].Timeline != "" {
			t.Fatal(active, n, err)
		}
		if _, err := s.GetRecord(ctx, 43, third); err != nil {
			t.Fatal(err)
		}
	})
}

func TestReconcileGmailRequiresExactUnregisteredLogin(t *testing.T) {
	db := openTestDatabase(t)
	ctx := t.Context()
	store := NewMuseTaskStore(db)
	now := time.Now().UTC()
	future := now.Add(time.Hour)
	for _, name := range []string{"confirmed", "another-task", "active", "bound", "wrong-error", "not-login", "not-finished", "bad-status", "other-kind"} {
		record := account.MuseRegistrationRecord{ID: name, AdminID: 1, LoginOnly: true, Result: "failed", Status: "failed", ErrorCode: "account_not_found", FinishedAt: &now, UpstreamStatus: 200, Timeline: "[]"}
		row := emailPoolEntryModel{Email: name + "@gmail.com", Kind: "gmail", Status: "used", Health: "review", UsedFor: "register:" + name, Metadata: "enc:fixture"}
		switch name {
		case "another-task":
			row.UsedFor = "register:later"
		case "active":
			row.ReservedUntil = &future
		case "bound":
			row.AccountID = 4
		case "wrong-error":
			record.ErrorCode = "otp_invalid"
		case "not-login":
			record.LoginOnly = false
		case "not-finished":
			record.FinishedAt = nil
		case "bad-status":
			record.UpstreamStatus = 502
		case "other-kind":
			row.Kind = "domain"
		}
		if err := store.CreateRecords(ctx, []account.MuseRegistrationRecord{record}); err != nil {
			t.Fatal(err)
		}
		if err := db.db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 2; i++ {
		if err := store.ReconcileUnregisteredGmail(ctx); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := NewEmailPoolRepository(db).ListEmailPool(ctx, "")
	if err != nil || len(rows) != 9 {
		t.Fatal(err)
	}
	for _, r := range rows {
		if (r.Status == "unused") != (r.Email == "confirmed@gmail.com") || r.Metadata != "enc:fixture" {
			t.Fatal("wrong release:", r.Email)
		}
	}
}

func TestReconcileMuseWebCheckpoint(t *testing.T) {
	db := openTestDatabase(t)
	ctx := t.Context()
	store := NewMuseTaskStore(db)
	now := time.Now().UTC()
	future := now.Add(time.Hour)
	const cause = "muse_accept_tos_failed"
	for _, name := range []string{"confirmed", "ordinary403", "not-finished", "registered", "bound", "wrong-status", "later-owner", "reserved", "other-error", "other-account", "domain"} {
		rec := account.MuseRegistrationRecord{ID: name, AdminID: 1, Status: "failed", Result: "failed", LastStep: "failed", LoginOnly: true, ErrorCode: cause, UpstreamStatus: 403, EncryptedUpstream: "confirmed", FinishedAt: &now, Timeline: `[{"step":"failed"}]`}
		pool := emailPoolEntryModel{Kind: "gmail", Email: name + "@gmail.com", Status: "used", Health: "review", LastError: cause, UsedFor: "register:" + name, Metadata: "preserved"}
		switch name {
		case "ordinary403":
			rec.EncryptedUpstream = "unknown"
		case "not-finished":
			rec.FinishedAt = nil
		case "registered":
			rec.LoginOnly = false
		case "bound":
			rec.AccountID = 4
		case "wrong-status":
			rec.UpstreamStatus = 500
		case "later-owner":
			pool.UsedFor = "register:newer"
		case "reserved":
			pool.ReservedUntil = &future
		case "other-error":
			pool.LastError = "other"
		case "other-account":
			pool.AccountID = 10
		case "domain":
			pool.Kind = "domain"
		}
		if err := store.CreateRecords(ctx, []account.MuseRegistrationRecord{rec}); err != nil {
			t.Fatal(err)
		}
		if err := db.db.Create(&pool).Error; err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := store.ReconcileLoginCheckpoints(ctx, func(sealed string) bool { return sealed == "confirmed" }); err != nil {
			t.Fatal(err)
		}
	}
	list, n, err := store.ListRecords(ctx, 1, "checkpoint", 1, 50)
	if err != nil || n != 6 {
		t.Fatal("wrong correction count", n, err)
	}
	for _, item := range list {
		if item.VerificationKind != "web" || item.LastStep != "checkpoint" || item.ErrorCode != "muse_confirm_challenge" || item.Result != "checkpoint" || item.EncryptedUpstream != "" {
			t.Fatal("wrong checkpoint summary", item.ID)
		}
	}
	var rows []emailPoolEntryModel
	if err := db.db.Find(&rows).Error; err != nil || len(rows) != 11 {
		t.Fatal("cannot verify pool")
	}
	for _, p := range rows {
		if (p.LastError == "checkpoint") != (p.Email == "confirmed@gmail.com") || p.Status != "used" || p.Health != "review" || p.Metadata != "preserved" {
			t.Fatal("incorrect mailbox change", p.Email, p.LastError)
		}
	}
	after, err := store.GetRecord(ctx, 1, "confirmed")
	if err != nil || after.EncryptedUpstream != "confirmed" || after.Timeline != `[{"step":"failed"}]` || after.FinishedAt == nil || !after.FinishedAt.Equal(now) {
		t.Fatal("overwrote original evidence", err)
	}
}

// Labelled Cookie imports kept the address only as the name; a rebind must
// not leave the replaced address on display.
func TestRebindRenamesAccountLabelledWithOldEmail(t *testing.T) {
	ctx := t.Context()
	repo := NewAccountRepository(openTestDatabase(t))
	prev, _, err := repo.UpsertByIdentity(ctx, account.Credential{
		Provider: account.ProviderMuse, AuthType: account.AuthTypeOAuth, Name: "old@example.com", UserID: "vm", SourceKey: "test",
		EncryptedAccessToken: testEncryptedToken, Enabled: true, AuthStatus: account.AuthStatusActive,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.CommitRebind(ctx, prev, "old@example.com", "new@example.com", "new-state", ""); err != nil {
		t.Fatal(err)
	}
	after, err := repo.Get(ctx, prev.ID)
	if err != nil || after.Email != "new@example.com" || after.Name != "new@example.com" {
		t.Fatal("old address still shown", after.Name, after.Email, err)
	}
}
