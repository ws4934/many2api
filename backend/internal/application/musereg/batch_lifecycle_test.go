package musereg

import (
	"slices"
	"testing"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	reg "github.com/chenyme/grok2api/backend/internal/infra/provider/muse/register"
)

// Simulate a sleeping worker whose checkpoint trails the interactive session.
// Nothing is scheduled; each test controls exactly when the runner wakes up.
func pausedBatch(t *testing.T, child *sessionPayload) (*Service, string) {
	t.Helper()
	s := registrationTestService(t, "")
	ctx := t.Context()
	now := s.now().Truncate(time.Microsecond)
	item := &batchItem{SessionID: "child", Email: "a@gmail.com", State: "awaiting_otp", Provider: "gmail"}
	batch := &batchTask{ID: "parent", AdminID: 1, State: "running", CreatedAt: now, ExpiresAt: now.Add(time.Hour), Items: []*batchItem{item}}
	row := account.AuthSession{ID: batch.ID, Kind: batchKind, AdminID: 1, Provider: account.ProviderMuse, ExpiresAt: batch.ExpiresAt}
	if err := s.storeBatch(ctx, row, batch, true); err != nil {
		t.Fatal(err)
	}
	if err := s.openRecords(ctx, 1, reg.TaskProxy{GroupID: "direct"}, batch.Items, true, batch.ExpiresAt); err != nil {
		t.Fatal(err)
	}
	if child != nil {
		row.ID, row.Kind = item.SessionID, sessionKind
		child.Kind, child.RecordID = "register", item.SessionID
		child.Reg = &reg.RegistrationState{ID: item.SessionID, Email: item.Email}
		if err := s.createSession(ctx, row, child); err != nil {
			t.Fatal(err)
		}
	}
	s.batchCancels[batch.ID] = func() {}
	return s, batch.ID
}

func TestBatchProjectsLiveTerminalBeforeNextTick(t *testing.T) {
	ctx := t.Context()
	s, id := pausedBatch(t, &sessionPayload{Status: "awaiting_login"})
	b, err := s.GetBatch(ctx, 1, id)
	if err != nil || !slices.Contains(b.Items[0].Actions, "approve_login") {
		t.Fatal(b, err)
	}
	if _, err = s.Cancel(ctx, b.Items[0].SessionID, 1); err != nil {
		t.Fatal(err)
	}
	b, err = s.GetBatch(ctx, 1, id)
	if err != nil || b.Completed != 1 || b.Cancelled != 1 || b.Items[0].State != "cancelled" || b.Items[0].Actions == nil || len(b.Items[0].Actions) != 0 {
		t.Fatal("stale decision or totals", b, err)
	}
}

func TestBatchCancelClosesPromptBeforeReturning(t *testing.T) {
	ctx := t.Context()
	s, id := pausedBatch(t, &sessionPayload{Status: "awaiting_login"})
	b, err := s.CancelBatch(ctx, 1, id)
	if err != nil {
		t.Fatal(err)
	}
	v, err := s.Get(ctx, b.Items[0].SessionID, 1)
	if err != nil || v.State != "cancelled" || len(v.Actions) != 0 {
		t.Fatal("child still accepts commands after cancellation", v.State, v.Actions, err)
	}
}

func TestBatchRecoversDiagnosticWhenChildExpired(t *testing.T) {
	ctx := t.Context()
	s, id := pausedBatch(t, nil)
	s.trace(1, "child", "start_failed", account.MuseRecordUpdate{Finish: true, Result: "failed", ErrorCode: "authorization_failed"})
	for range 2 {
		b, err := s.GetBatch(ctx, 1, id)
		if err != nil || b.Failed != 1 || b.Items[0].ErrorCode != "authorization_failed" || b.Items[0].ErrorMessage == "" {
			t.Fatal("lost child diagnostic", b, err)
		}
		row, task, err := s.loadBatch(ctx, 1, id)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = s.advanceBatch(ctx, ctx, row, task); err != nil {
			t.Fatal(err)
		}
	}
}

func TestLateBatchCancellationPreservesCommittedResult(t *testing.T) {
	ctx := t.Context()
	s, id := pausedBatch(t, &sessionPayload{Status: "done", RegistrationResult: "success", AccountID: 42, Result: &ResultView{AccountID: 42, Email: "a@gmail.com"}})
	if _, err := s.CancelBatch(ctx, 1, id); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		row, task, err := s.loadBatch(ctx, 1, id)
		if err != nil {
			t.Fatal(err)
		}
		if terminal(task.State) {
			break
		}
		if _, err = s.advanceBatch(ctx, ctx, row, task); err != nil {
			t.Fatal(err)
		}
	}
	b, err := s.GetBatch(ctx, 1, id)
	if err != nil || b.State != "done" || b.Succeeded != 1 || b.Items[0].Result == nil || b.Items[0].Result.AccountID != 42 {
		t.Fatal("late cancellation replaced success", b, err)
	}
}

func TestBatchCancelWaitsForCommittedCommand(t *testing.T) {
	ctx := t.Context()
	s, id := pausedBatch(t, &sessionPayload{Status: "confirming"})
	b, err := s.CancelBatch(ctx, 1, id)
	if err != nil || b.State != "cancelling" || b.Completed != 0 || b.Items[0].State != "confirming" || b.Items[0].Actions == nil || len(b.Items[0].Actions) > 0 {
		t.Fatal("in-flight confirmation was interrupted", b, err)
	}
	row, task, err := s.loadBatch(ctx, 1, id)
	if err != nil {
		t.Fatal(err)
	}
	if wait, err := s.advanceBatch(ctx, ctx, row, task); err != nil || !wait {
		t.Fatal("runner did not wait for effect", wait, err)
	}
}

func TestBatchSummariesUseUpstreamIdentity(t *testing.T) {
	s := &Service{}
	batch := s.batchView(&batchTask{Items: []*batchItem{
		{State: "done", RegistrationResult: "success", Result: &ResultView{AccountCreated: true}},
		{State: "done", RegistrationResult: "success", Result: &ResultView{AccountCreated: true, Existing: true}},
		{State: "done", RegistrationResult: "success", Result: &ResultView{Existing: true}},
		{State: "done", RegistrationResult: "success"}, // no evidence in a legacy checkpoint
		{State: "done", RegistrationResult: "waitlist"},
		{State: "blocked", RegistrationResult: "checkpoint"},
		{State: "done", RegistrationResult: "face"},
		{State: "done", RegistrationResult: "age"},
		{State: "blocked", RegistrationResult: "blocked"},
		{State: "failed", RegistrationResult: "failed"},
		{State: "cancelled", RegistrationResult: "cancelled"},
		{State: "pending"},
	}})
	if batch.Total != 12 || batch.Completed != 11 || batch.Registered != 1 || batch.LoggedIn != 2 || batch.Unclassified != 1 || batch.Succeeded != 4 ||
		batch.Waitlisted != 1 || batch.VerificationRequired != 3 || batch.WaitingAccess != 4 ||
		batch.Blocked != 1 || batch.Failed != 1 || batch.Cancelled != 1 {
		t.Fatal("mixed outcomes", batch)
	}
}

func TestBatchLegacyReceiptDistinguishesLogin(t *testing.T) {
	ctx := t.Context()
	s, id := pausedBatch(t, nil)
	s.trace(1, "child", "saved", account.MuseRecordUpdate{Result: "success", LoginOnly: true, AccountID: 42, Attempted: true, Finish: true})
	session, task, err := s.loadBatch(ctx, 1, id)
	if err != nil {
		t.Fatal(err)
	}
	task.Items[0].State, task.State = "done", "done"
	if err := s.storeBatch(ctx, session, task, false); err != nil {
		t.Fatal(err)
	}
	v, err := s.GetBatch(ctx, 1, id)
	if err != nil || v.LoggedIn != 1 || v.Registered != 0 || v.Unclassified != 0 || v.Items[0].Result == nil || !v.Items[0].Result.Existing || v.Items[0].Result.AccountID != 42 {
		t.Fatal("lost login receipt", v, err)
	}
}

func TestBatchRecoversNonErrorVerificationReceipt(t *testing.T) {
	ctx := t.Context()
	s, id := pausedBatch(t, nil)
	reply := &reg.UpstreamResponse{Source: "GET /access", Status: 200, Format: "json", Body: `{"resolvedDestination":"checkpoint","status":{"ccvStatus":"required"}}`,
		Verification: reg.Verification{Kind: "ccv", Field: "status.ccvStatus", Value: "required"}}
	patch := account.MuseRecordUpdate{Finish: true, Result: "checkpoint", LoginOnly: true}
	s.attachReceipt(&patch, reply)
	s.trace(1, "child", "checkpoint", patch)
	v, err := s.GetBatch(ctx, 1, id)
	if err != nil || v.VerificationRequired != 1 || v.Failed != 0 || v.Items[0].Upstream == nil || *v.Items[0].Upstream != *reply || v.Items[0].ErrorMessage != "" {
		t.Fatal("lost verification receipt when child expired", err)
	}
}
