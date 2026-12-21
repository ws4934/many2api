package musereg

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/infra/provider/muse/register"
)

func TestProgressBatchCheckpointsAndDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var writes []account.MuseRecordUpdate
		b := &progressBatch{now: time.Now, write: func(change account.MuseRecordUpdate) {
			writes = append(writes, change)
		}}
		start := time.Now()
		b.step("home")
		time.Sleep(50 * time.Millisecond)
		b.step("auth_ready")
		if len(writes) != 0 {
			t.Fatal("ordinary steps wrote separately")
		}
		b.step("otp_sent")
		if len(writes) != 1 || writes[0].Event.Step != "otp_sent" || len(writes[0].Earlier) != 2 ||
			writes[0].Earlier[0].Step != "home" || writes[0].Earlier[1].Step != "auth_ready" ||
			!writes[0].Earlier[0].At.Equal(start) || !writes[0].Earlier[1].At.Equal(time.Now()) {
			t.Fatal("checkpoint did not preserve ordered timestamps", writes)
		}
		b.step("access")
		time.Sleep(351 * time.Millisecond)
		synctest.Wait()
		if len(writes) != 2 || writes[1].Event.Step != "access" {
			t.Fatal("delayed progress missing")
		}
		b.step("contacts_ready")
		b.flush() // early return from the provider
		b.flush()
		time.Sleep(time.Second)
		synctest.Wait()
		if len(writes) != 3 || writes[2].Event.Step != "contacts_ready" {
			t.Fatal("dropped or duplicated trailing step")
		}
	})
}

func TestRegistrationStatsWindowAndPrivacy(t *testing.T) {
	s := registrationTestService(t, "")
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	s.now = func() time.Time { return now }
	reg := &register.RegistrationState{Email: "private-marker@example.org", TaskProxy: &register.TaskProxy{EncryptedProxyURL: "private-marker"}}
	s.recordRegistration("ungrouped", reg, true)
	report, err := s.RegistrationStats(ctx)
	groups := report.Groups
	if err != nil || len(groups) != 0 || report.Totals != (RegistrationTotals{}) {
		t.Fatal("legacy row treated as direct", groups, err)
	}
	reg.TaskProxy.GroupID = "77"
	reg.TaskProxy.GroupName = "old"
	for i := 0; i <= 30; i++ {
		now = now.Add(time.Second)
		reg.Outcome = account.MuseProduct
		if i > 11 {
			reg.Outcome = account.MuseFail
		}
		if i == 12 {
			reg.Outcome = account.MuseCheckpoint
		}
		if i == 30 {
			reg.Outcome = account.MuseWaitlist
			reg.TaskProxy.GroupName = "renamed"
		}
		s.recordRegistration(fmt.Sprintf("private-marker-%d", i), reg, true)
	}
	reg.Outcome = account.MuseProduct
	s.recordRegistration("private-marker-30", reg, true)
	reg.TaskProxy = &register.TaskProxy{GroupID: "direct"}
	now = now.Add(time.Second)
	s.recordRegistration("direct-failed-save", reg, false)
	report, err = s.RegistrationStats(ctx)
	groups = report.Groups
	if err != nil || len(groups) != 2 {
		t.Fatal(groups, err)
	}
	// The first PRODUCT is out of the display window but must still count.
	want := RegistrationTotals{Total: 32, Successes: 12, Unsuccessful: 20, Failures: 18, Checkpoints: 1, Waitlisted: 1, SuccessRate: 38}
	if report.Totals != want {
		t.Fatalf("totals=%+v want=%+v", report.Totals, want)
	}
	direct, g := groups[0], groups[1]
	if direct.ID != "direct" || direct.SuccessRate != 0 || direct.Results[0].Outcome != account.MuseFail {
		t.Fatal("incorrect direct group", direct)
	}
	if g.ID != "77" || g.Name != "renamed" || len(g.Results) != 30 || g.Successes != 11 || g.SuccessRate != 37 || g.Results[0].Outcome != account.MuseProduct || g.Results[11].Outcome != account.MuseCheckpoint || g.Results[29].Outcome != account.MuseWaitlist {
		t.Fatal("bad window", g)
	}
	for i := 1; i < len(g.Results); i++ {
		if !g.Results[i].FinishedAt.After(g.Results[i-1].FinishedAt) {
			t.Fatal("chronological order lost")
		}
	}
	raw, err := json.Marshal(report)
	if err != nil || strings.Contains(string(raw), "private-marker") {
		t.Fatal("leaked task id, address or proxy")
	}
}

func TestRegistrationRecoveryPreservesSavedAndCountsExpiredAttempts(t *testing.T) {
	ctx := t.Context()
	s := registrationTestService(t, "")
	start := s.now().Truncate(time.Microsecond)
	expires := start.Add(20 * time.Minute)
	route := register.TaskProxy{GroupID: "direct"}
	for _, id := range []string{"committed", "sent", "preflight", "cancelled", "change"} {
		state := &register.RegistrationState{ID: id, TaskProxy: &route, Email: id + "@example.org"}
		if err := s.openRecords(ctx, 1, route, []*batchItem{{SessionID: id, Email: state.Email}}, false, expires); err != nil {
			t.Fatal(err)
		}
		if id == "preflight" {
			continue
		}
		s.progress(1, id)("waiting")
		if id == "cancelled" {
			s.trace(1, id, "cancelled", account.MuseRecordUpdate{Result: "cancelled", Finish: true})
			continue
		}
		if id == "committed" || id == "change" {
			session := account.AuthSession{ID: id, AdminID: 1, Provider: account.ProviderMuse, Kind: sessionKind, ExpiresAt: expires}
			p := &sessionPayload{Kind: "register", RecordID: id, Status: "confirming", Reg: state, CreatedAt: start}
			if id == "change" {
				p.FollowUp = &RebindInput{EmailProvider: "manual"}
			}
			if err := s.createSession(ctx, session, p); err != nil {
				t.Fatal(err)
			}
			// The account committed but the interactive checkpoint did not.
			s.trace(1, id, "saved", account.MuseRecordUpdate{AccountID: 11, Result: "success", Attempted: true})
		}
	}
	other := NewService(s.registrar, s.pool, nil, s.accounts, s.sessions, s.cipher, Config{})
	now := start.Add(6 * time.Minute)
	other.now = func() time.Time { return now }
	if err := other.recoverTasks(ctx); err != nil {
		t.Fatal(err)
	}
	view, err := other.Get(ctx, "committed", 1)
	if err != nil || view.State != "done" || view.RegistrationResult != "success" || view.AccountID != 11 {
		t.Fatal(view.State, view.RegistrationResult, err)
	}
	now = expires.Add(5 * time.Minute)
	for range 2 {
		if err := other.recoverTasks(ctx); err != nil {
			t.Fatal(err)
		}
	}
	row, err := other.Record(ctx, 1, "change")
	if err != nil || row.Status != "success" || row.LastStep != "rebind_failed" || row.ErrorMessage != errorMessages["followup_failed"] {
		t.Fatal(row, err)
	}
	row, err = other.Record(ctx, 1, "committed")
	if err != nil || row.Status != "success" || row.LastStep != "finished" || row.ErrorMessage != "" {
		t.Fatal(row, err)
	}
	row, err = other.Record(ctx, 1, "sent")
	if err != nil || row.Status != "failed" || row.LastStep != "expired" || row.FinishedAt == nil || !row.FinishedAt.Equal(expires) {
		t.Fatal(row, err)
	}
	report, err := other.RegistrationStats(ctx)
	if err != nil || report.Totals != (RegistrationTotals{Total: 3, Successes: 2, Unsuccessful: 1, Failures: 1, SuccessRate: 67}) {
		t.Fatal(report.Totals, err)
	}
}
