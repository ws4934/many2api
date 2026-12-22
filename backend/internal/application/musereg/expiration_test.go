package musereg

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/domain/emailpool"
	reg "github.com/chenyme/grok2api/backend/internal/infra/provider/muse/register"
)

func TestExpiredWorkIsSettledOnceWithoutReplay(t *testing.T) {
	ctx := t.Context()
	for _, state := range []string{"starting", "sending_otp", "awaiting_otp", "awaiting_login", "awaiting_account_selection", "confirming"} {
		t.Run(state, func(t *testing.T) {
			s := registrationTestService(t, "")
			if _, err := s.ImportEmailPoolLines(ctx, []string{"unused@gmail.com----ya29.fixture"}); err != nil {
				t.Fatal(err)
			}
			entry, _, err := s.pool.ClaimSingleGmail(ctx, "unused@gmail.com", 0, 0, "register:unfinished")
			if err != nil {
				t.Fatal(err)
			}
			owner := "register:unfinished"
			now := s.now().Truncate(time.Microsecond)
			expires := now.Add(time.Minute)
			row := account.AuthSession{ID: "unfinished", TaskType: "register", Kind: sessionKind, AdminID: 1, Provider: account.ProviderMuse, ExpiresAt: expires}
			if err = s.openRecords(ctx, 1, reg.TaskProxy{GroupID: "direct"}, []*batchItem{{SessionID: row.ID, Email: entry.Email}}, false, expires.Add(preflightTTLBuffer)); err != nil {
				t.Fatal(err)
			}
			p := &sessionPayload{Reg: &reg.RegistrationState{ID: row.ID, Email: entry.Email, CSRFToken: "private-marker"}, Kind: "register", RecordID: row.ID, CreatedAt: now, Reservation: owner, PoolID: entry.ID, Status: state, ReleaseBeforeSend: true, Startup: &StartupTiming{}, InviteCodes: []string{"private-marker"}}
			if state != "starting" {
				p.Startup.SendingAt = now.UnixMilli()
			}
			if state == "awaiting_account_selection" {
				p.Reg.MetaAccounts = []reg.MetaAccount{{ID: "0"}}
			}
			if err = s.createSession(ctx, row, p); err != nil {
				t.Fatal(err)
			}
			later := expires.Add(time.Second)
			s.now = func() time.Time { return later }
			if _, err = s.Get(ctx, row.ID, 1); !errors.Is(err, ErrSessionNotFound) {
				t.Fatal("interactive TTL extended")
			}
			for range 2 {
				if err = s.recoverTasks(ctx); err != nil {
					t.Fatal(err)
				}
			}
			view, err := s.Get(ctx, row.ID, 1)
			if err != nil || view.State != "failed" || len(view.Actions) != 0 || len(view.MetaAccounts) > 0 || !view.ExpiresAt.Equal(expires) {
				t.Fatal(view, err)
			}
			if _, err = s.Get(ctx, row.ID, 2); !errors.Is(err, ErrSessionForbidden) {
				t.Fatal("wrong owner", err)
			}
			if _, err = s.SubmitOTP(ctx, row.ID, 1, "123456"); !errors.Is(err, ErrSessionDone) {
				t.Fatal("replayed", err)
			}
			record, err := s.Record(ctx, 1, row.ID)
			if err != nil || record.Status != "failed" || record.FinishedAt == nil {
				t.Fatal(record, err)
			}
			stored, err := s.sessions.Get(ctx, row.ID, later)
			if err != nil || !stored.Finished || stored.Revision != 1 {
				t.Fatal("not settled once", err, stored.Revision)
			}
			plain, err := s.cipher.Decrypt(stored.EncryptedState)
			if err != nil || strings.Contains(plain, "private-marker") {
				t.Fatal("unredacted result")
			}
			mailbox, err := s.pool.GetPoolEntry(ctx, entry.ID)
			want := emailpool.Review
			if state == "starting" {
				want = emailpool.Available
			}
			if err != nil || mailbox.State(later) != want || mailbox.ReservedUntil != nil {
				t.Fatal(mailbox.State(later), err)
			}
			later = later.Add(25 * time.Hour)
			if err = s.recoverTasks(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err = s.Get(ctx, row.ID, 1); !errors.Is(err, ErrSessionNotFound) {
				t.Fatal("retained summary", err)
			}
		})
	}
}

func TestExpiredBatchPreservesCommittedChild(t *testing.T) {
	for _, login := range []bool{false, true} {
		ctx := t.Context()
		s, id := pausedBatch(t, &sessionPayload{Status: "confirming", CreatedAt: time.Now()})
		s.trace(1, "child", "saved", account.MuseRecordUpdate{Result: "success", LoginOnly: login, AccountID: 72, Attempted: true})
		now := s.now().Add(3 * time.Hour)
		s.now = func() time.Time { return now }
		if err := s.recoverTasks(ctx); err != nil {
			t.Fatal(err)
		}
		b, err := s.GetBatch(ctx, 1, id)
		if err != nil || b.State != "done" || b.Succeeded != 1 || b.Items[0].Result == nil || b.Items[0].Result.AccountID != 72 || b.Items[0].Result.Existing != login || (b.LoggedIn == 1) != login || (b.Registered == 1) == login || len(b.Items[0].Actions) > 0 {
			t.Fatal(b, err)
		}
	}
}

func TestRebindReceiptSurvivesExpiredConfirmation(t *testing.T) {
	ctx := t.Context()
	s, adds := accountFlowFixture(t, "main_app", nil, false)
	_, rec := awaitRegistration(t, s, StartInput{})
	del := true
	view, err := s.StartRebind(ctx, 1, RebindInput{AccountID: rec.AccountID, EmailProvider: "manual", NewEmail: "new@example.org", DeleteOld: &del})
	if err != nil {
		t.Fatal(err)
	}
	store := s.sessions
	s.sessions = missedFinish{store}
	_, err = s.SubmitOTP(ctx, view.SessionID, 1, "123456")
	s.sessions = store
	if !errors.Is(err, ErrSessionStorage) {
		t.Fatal(err)
	}
	other := NewService(nil, s.pool, nil, s.accounts, store, s.cipher, s.cfg) // no network client
	now := view.ExpiresAt.Add(time.Hour)
	other.now = func() time.Time { return now }
	if err := other.recoverTasks(ctx); err != nil {
		t.Fatal(err)
	}
	v, err := other.Get(ctx, view.SessionID, 1)
	if err != nil || v.State != "done" || v.Result == nil || v.Result.NewEmail != "new@example.org" || len(v.Actions) > 0 || adds.Load() != 1 {
		t.Fatal(v.State, err)
	}
}
