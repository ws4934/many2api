package musereg

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/emailpool"
)

func TestRebindOmniMailKeyWithoutEmail(t *testing.T) {
	cfg := Config{OmniMailBaseURL: "https://mail.example.org", OmniMailPassword: "om_sk_fixture", ICloudForward: "f@example.org"}
	for _, name := range []string{"omnimail", "icloud"} {
		if err := validateRebind(RebindInput{EmailProvider: name}, cfg); err != nil {
			t.Fatal(name, err)
		}
	}
	cfg.OmniMailPassword = "password"
	if err := validateRebind(RebindInput{EmailProvider: "omnimail"}, cfg); err == nil {
		t.Fatal("accepted password without login email")
	}
}

func TestBindingCheckAndContactChanges(t *testing.T) {
	for _, scenario := range []string{"remove", "keep", "partial_final", "partial_before_remove", "malformed_final"} {
		t.Run(scenario, func(t *testing.T) {
			var change, removed atomic.Bool
			var roots atomic.Int32
			ctx := t.Context()
			s, adds := accountFlowFixture(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
				if !change.Load() {
					return false
				}
				if r.URL.Path == "/bootstrap" {
					w.Header().Add("Set-Cookie", "hatch_sess=rotation-fixture; Domain=.muse.ai; Path=/; HttpOnly; Secure")
				}
				if r.URL.Path != "/ac/api/graphql/" {
					return false
				}
				switch r.FormValue("fb_api_req_friendly_name") {
				case "FXAccountsCenterUnifiedDeleteContactPointMutation":
					removed.Store(true)
				case "FXAccountsCenterUnifiedContactPointRootQuery":
					n := roots.Add(1)
					if (n == 3 && scenario == "partial_final") || (n == 2 && scenario == "partial_before_remove") {
						contacts := `{"contact_point_type":"EMAIL","contact_point_status":"CONFIRMED","normalized_contact_point":"new@example.org"}`
						if n == 2 {
							contacts += `,{"contact_point_type":"EMAIL","contact_point_status":"CONFIRMED","normalized_contact_point":"selected@gmail.com"}`
						}
						io.WriteString(w, `{"errors":[{"message":"private-marker"}],"data":{"fxcal_settings":{"node":{"all_contact_points":[`+contacts+`]}}}}`)
						return true
					}
					if n == 3 && scenario == "malformed_final" {
						io.WriteString(w, `{"data":{"fxcal_settings":{"node":{"all_contact_points":[null,{"contact_point_type":"EMAIL","contact_point_status":"CONFIRMED","normalized_contact_point":"new@example.org"}]}}}}`)
						return true
					}
				}
				return false
			}, false)
			_, record := awaitRegistration(t, s, StartInput{})
			id := record.AccountID
			old, _, err := s.accounts.GetCredentialState(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			check, err := s.CheckBinding(ctx, id)
			if err != nil || !check.LocalConfirmed || check.LocalEmail != old.Email || len(check.Emails) != 2 || adds.Load() != 0 {
				t.Fatal("bad binding check", err)
			}
			afterRead, _, _ := s.accounts.GetCredentialState(ctx, id)
			if snapshotCredential(old) != snapshotCredential(afterRead) {
				t.Fatal("read updated the account")
			}
			change.Store(true)
			deleteOld := scenario != "keep"
			v, err := s.StartRebind(ctx, 1, RebindInput{AccountID: id, NewEmail: "new@example.org", EmailProvider: "manual", DeleteOld: &deleteOld})
			if err != nil {
				t.Fatal(err)
			}
			done, err := s.SubmitOTP(ctx, v.SessionID, 1, "123456")
			if err != nil {
				t.Fatal(err)
			}
			after, _, err := s.accounts.GetCredentialState(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			rows, err := s.ListEmailPool(ctx, "gmail")
			if err != nil || len(rows) != 1 {
				t.Fatal("mailbox missing", err)
			}
			if scenario != "remove" && (rows[0].AccountID != id || rows[0].State != "bound") {
				t.Fatal("unconfirmed release", rows[0].State)
			}
			if scenario == "partial_before_remove" || scenario == "keep" {
				if removed.Load() {
					t.Fatal("unexpected removal")
				}
			}
			if scenario != "remove" && scenario != "keep" {
				want := "reconciling"
				if scenario == "partial_before_remove" {
					want = "blocked"
				}
				if done.State != want || !removed.Load() && scenario != "partial_before_remove" || after.Email != old.Email || snapshotCredential(after) != snapshotCredential(old) {
					t.Fatal("accepted incomplete contacts", done.State, done.ErrorCode)
				}
				if want == "reconciling" {
					if len(done.Actions) != 0 || done.ErrorMessage != "" {
						t.Fatal("exposed action during automatic check")
					}
					// A restarted runner reads the now-complete list. No mutation is replayed.
					other := NewService(s.registrar, s.pool, nil, s.accounts, s.sessions, s.cipher, s.cfg)
					at := s.now().Add(30 * time.Second)
					other.now = func() time.Time { return at }
					if err := other.recoverTasks(ctx); err != nil {
						t.Fatal(err)
					}
					final := waitStart(t, other, done.SessionID, func(v SessionView) bool { return terminal(v.State) })
					if final.State != "done" || final.Result == nil || final.Result.NewEmail != "new@example.org" || adds.Load() != 1 {
						t.Fatal(final.State, final.ErrorCode, adds.Load())
					}
					rows, err = s.ListEmailPool(ctx, "gmail")
					if err != nil || rows[0].State != "available" {
						t.Fatal(rows, err)
					}
				}
				return
			}
			if done.State != "done" || done.Result == nil || done.Result.KeptOldEmail == deleteOld || after.Email != "new@example.org" || after.Name != after.Email || after.EncryptedAccessToken == old.EncryptedAccessToken || after.EncryptedRefreshToken == old.EncryptedRefreshToken {
				t.Fatal("missing rotation", done.State, done.ErrorCode)
			}
			if deleteOld && (rows[0].State != "available" || !removed.Load()) {
				t.Fatal("old mailbox not released")
			}
			for _, jar := range []string{after.EncryptedAccessToken, after.EncryptedRefreshToken} {
				raw, err := s.cipher.Decrypt(jar)
				if err != nil || !strings.Contains(raw, "rotation-fixture") || strings.Contains(raw, "meta-datr") {
					t.Fatal("invalid persisted jar")
				}
			}
		})
	}
}

func TestKeepOldRebindTimeline(t *testing.T) {
	ctx := t.Context()
	s, _ := registrationFlowFixture(t, "main_app")
	remove := false
	v, _ := awaitRegistration(t, s, StartInput{AutoRebind: &RebindInput{EmailProvider: "manual", NewEmail: "new@example.org", LegacyDeleteOld: &remove}})
	if v.NextSessionID == "" {
		t.Fatal("no follow-up")
	}
	done, err := s.SubmitOTP(ctx, v.NextSessionID, 1, "123456")
	if err != nil || done.State != "done" {
		t.Fatal(done.State, err)
	}
	row, err := s.Record(ctx, 1, v.SessionID)
	if err != nil || row.LastStep != "retained" || row.Status != "success" {
		t.Fatal(row.LastStep, err)
	}
	for _, ev := range row.Timeline {
		if ev.Step == "released" || ev.Step == "original_removed" {
			t.Fatal("bad step")
		}
	}
}

func TestRebindIncompleteReadRecoveredWithoutRepeatingMutations(t *testing.T) {
	ctx := t.Context()
	var verified, removed atomic.Int32
	var alternate atomic.Int32
	s, adds := accountFlowFixture(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/ac/api/graphql/" {
			return false
		}
		switch r.FormValue("fb_api_req_friendly_name") {
		case "FXAccountsCenterUnifiedVerifyContactPointMutation":
			verified.Add(1)
		case "FXAccountsCenterUnifiedDeleteContactPointMutation":
			removed.Add(1)
		case "FXAccountsCenterUnifiedContactPointRootQuery":
			if verified.Load() == 0 {
				return false
			}
		case "FXAccountsCenterUnifiedContactPointManageDefaultQuery":
			if verified.Load() == 0 {
				return false
			}
			alternate.Add(1)
			contacts := `{"contact_point_type":"EMAIL","normalized_contact_point":"new@example.org","contact_point_status":"CONFIRMED"}`
			if removed.Load() == 0 {
				contacts += `,{"contact_point_type":"EMAIL","normalized_contact_point":"selected@gmail.com","contact_point_status":"CONFIRMED"}`
			}
			io.WriteString(w, `{"data":{"fxcal_settings":{"node":{"all_contact_points":[`+contacts+`]}}}}`)
			return true
		default:
			return false
		}
		io.WriteString(w, `{"data":null,"errors":[{"message":"Incomplete result"}]}`)
		return true
	}, false)
	_, record := awaitRegistration(t, s, StartInput{})
	del := true
	v, err := s.StartRebind(ctx, 1, RebindInput{AccountID: record.AccountID, EmailProvider: "manual", NewEmail: "new@example.org", DeleteOld: &del})
	if err != nil {
		t.Fatal(err)
	}
	done, err := s.SubmitOTP(ctx, v.SessionID, 1, "123456")
	if err != nil || done.State != "done" || verified.Load() != 1 || removed.Load() != 1 || alternate.Load() != 2 || adds.Load() != 1 {
		t.Fatal(done, err, verified.Load(), removed.Load(), alternate.Load())
	}
}

func TestSyncVerifiedBindingAfterLostFinalRead(t *testing.T) {
	ctx := t.Context()
	var missing, visible atomic.Bool
	s, adds := accountFlowFixture(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/ac/api/graphql/" {
			return false
		}
		switch r.FormValue("fb_api_req_friendly_name") {
		case "FXAccountsCenterUnifiedDeleteContactPointMutation":
			missing.Store(true)
		case "FXAccountsCenterUnifiedContactPointRootQuery":
			if missing.Load() && !visible.Load() {
				io.WriteString(w, `{"errors":[{}],"data":null}`)
				return true
			}
		}
		return false
	}, false)
	_, record := awaitRegistration(t, s, StartInput{})
	id := record.AccountID
	if err := s.pool.AddEmailPoolEntry(ctx, emailpool.Entry{Email: "new@example.org", Kind: "domain", Provider: "omnimail"}); err != nil {
		t.Fatal(err)
	}
	del := true
	v, err := s.StartRebind(ctx, 1, RebindInput{AccountID: id, EmailProvider: "manual", NewEmail: "new@example.org", DeleteOld: &del})
	if err != nil {
		t.Fatal(err)
	}
	v, err = s.SubmitOTP(ctx, v.SessionID, 1, "123456")
	if err != nil || v.State != "reconciling" {
		t.Fatal(v.State, err)
	}
	v = exhaustBindingChecks(t, s, v)
	if v.State != "failed" || !v.BindingReview || v.ErrorCode != "accountscenter_incomplete" {
		t.Fatal(v, err)
	}
	if _, err = s.SyncBinding(ctx, id, "selected@gmail.com", "new@example.org"); err == nil {
		t.Fatal("synced incomplete list")
	}
	visible.Store(true)
	if _, err = s.SyncBinding(ctx, id, "selected@gmail.com", "wrong@example.org"); err == nil {
		t.Fatal("unconfirmed target")
	}
	result, err := s.SyncBinding(ctx, id, "selected@gmail.com", "new@example.org")
	if err != nil || !result.LocalConfirmed || result.LocalEmail != "new@example.org" || adds.Load() != 1 {
		t.Fatal(result, err)
	}
	old, _ := s.ListEmailPool(ctx, "gmail")
	target, _ := s.ListEmailPool(ctx, "domain")
	if len(old) != 1 || old[0].State != "available" || len(target) != 1 || target[0].AccountID != id || target[0].State != "bound" {
		t.Fatal(old, target)
	}
	if _, err = s.SyncBinding(ctx, id, "selected@gmail.com", "new@example.org"); err == nil {
		t.Fatal("stale dialog accepted")
	}
}

func TestCallbackFailureBeforeMailboxAllocation(t *testing.T) {
	var calls atomic.Int32
	s, adds := accountFlowFixture(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/ac/":
			http.Redirect(w, r, "/oidc/callback/?code=private-marker", 302)
			return true
		case "/oidc/callback/":
			w.WriteHeader(404)
			io.WriteString(w, `<html>"DTSGInitialData",[],{"token":"private-marker"}</html>`)
			return true
		case "/ac/api/graphql/":
			t.Error("query after callback failure")
		}
		return false
	}, false)
	mail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); w.WriteHeader(500) }))
	defer mail.Close()
	s.cfg.OmniMailBaseURL, s.cfg.OmniMailEmail, s.cfg.OmniMailPassword, s.cfg.OmniMailDomain = mail.URL, "admin@example.org", "fixture", "example.org"
	ctx := t.Context()
	_, row := awaitRegistration(t, s, StartInput{})
	before, _, err := s.accounts.GetCredentialState(ctx, row.AccountID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.StartRebind(ctx, 1, RebindInput{AccountID: row.AccountID, EmailProvider: "omnimail"})
	var failure *StartFailure
	if !errors.As(err, &failure) || failure.code != "accountscenter_callback_failed" || failure.upstream.HTTPStatus() != 404 || calls.Load() != 0 || adds.Load() != 0 {
		t.Fatal("unexpected preflight", err, calls.Load(), adds.Load())
	}
	after, _, err := s.accounts.GetCredentialState(ctx, row.AccountID)
	if err != nil || snapshotCredential(before) != snapshotCredential(after) {
		t.Fatal("changed account on callback failure")
	}
}

func TestMissingRebindAccount(t *testing.T) {
	s := registrationTestService(t, "http://127.0.0.1:1")
	_, startErr := s.StartRebind(t.Context(), 1, RebindInput{AccountID: 2, EmailProvider: "manual", NewEmail: "new@example.org"})
	_, checkErr := s.CheckBinding(t.Context(), 2)
	for _, err := range []error{startErr, checkErr} {
		var failure *StartFailure
		if !errors.As(err, &failure) || failure.code != "rebind_account_missing" || failure.upstream != nil || failure.Error() == "" {
			t.Fatal("missing local account misclassified", err)
		}
	}
}

// A correlated success receipt completes the change. Only an incomplete
// receipt needs another contact read; never repeat a mutation.
func TestRebindFinalRead(t *testing.T) {
	for _, tc := range []struct {
		name           string
		wantOK, review bool
	}{
		{"confirmed-receipt", true, false},
		{"login-expired", false, true},
		{"web-security", false, true},
		{"delayed-list", true, false},
		{"partial-then-complete", true, false},
		{"missing-receipt", false, true},
		{"failed-receipt", false, false},
		{"error-code", false, false},
		{"stale-then-expired", false, true},
		{"different-receipt", false, false},
		{"contradictory-list", false, true},
		{"conflicting-manage", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var deletes, verifies, reads, postRemoval atomic.Int32
			s, adds := accountFlowFixture(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path != "/ac/api/graphql/" {
					return false
				}
				op := r.FormValue("fb_api_req_friendly_name")
				switch op {
				case "FXAccountsCenterUnifiedVerifyContactPointMutation":
					verifies.Add(1)
				case "FXAccountsCenterUnifiedDeleteContactPointMutation":
					deletes.Add(1)
					var input struct {
						ID string `json:"client_mutation_id"`
					}
					if json.Unmarshal([]byte(r.FormValue("variables")), &input) != nil || input.ID == "" {
						t.Error("missing mutation ID")
					}
					if tc.name == "different-receipt" {
						input.ID = "unrelated"
					}
					if tc.name == "missing-receipt" {
						io.WriteString(w, `{"data":null}`)
						return true
					}
					receipt := map[string]any{"client_mutation_id": input.ID, "success": tc.name != "failed-receipt", "error_code": nil, "error_text": ""}
					switch tc.name {
					case "error-code":
						receipt["error_code"] = 42
					case "confirmed-receipt", "different-receipt", "failed-receipt":
						// Keep the echoed request ID.
					default:
						delete(receipt, "client_mutation_id")
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"xfb_delete_feta_contact_point": receipt}})
					return true
				}
				if deletes.Load() == 0 {
					return false
				}
				postRemoval.Add(1)
				both := `{"data":{"fxcal_settings":{"node":{"all_contact_points":[{"contact_point_type":"EMAIL","normalized_contact_point":"selected@gmail.com","contact_point_status":"CONFIRMED"},{"contact_point_type":"EMAIL","normalized_contact_point":"new@example.org","contact_point_status":"CONFIRMED"}]}}}}`
				switch tc.name {
				case "delayed-list", "contradictory-list", "partial-then-complete", "stale-then-expired":
					if op != "FXAccountsCenterUnifiedContactPointRootQuery" {
						return false
					}
					n := reads.Add(1)
					if n > 1 && tc.name == "stale-then-expired" {
						w.WriteHeader(401)
					} else if n > 1 && tc.name != "contradictory-list" {
						io.WriteString(w, `{"data":{"fxcal_settings":{"node":{"all_contact_points":[{"contact_point_type":"EMAIL","normalized_contact_point":"new@example.org","contact_point_status":"CONFIRMED"}]}}}}`)
					} else if tc.name == "partial-then-complete" {
						io.WriteString(w, `{"data":null,"errors":[{"message":"Incomplete result"}]}`)
					} else {
						io.WriteString(w, both)
					}
				case "web-security":
					w.WriteHeader(403)
					io.WriteString(w, webCheckpointReply)
				case "login-expired":
					w.WriteHeader(401)
				case "conflicting-manage":
					if op == "FXAccountsCenterUnifiedContactPointManageDefaultQuery" {
						io.WriteString(w, both)
					} else if op == "FXAccountsCenterUnifiedContactPointRootQuery" {
						io.WriteString(w, `{"redirect":"/"}`)
					} else {
						io.WriteString(w, `{"data":{}}`)
					}
				default:
					io.WriteString(w, `{"redirect":"/"}`)
				}
				return true
			}, false)
			ctx := t.Context()
			_, row := awaitRegistration(t, s, StartInput{})
			id := row.AccountID
			if err := s.pool.AddEmailPoolEntry(ctx, emailpool.Entry{Email: "new@example.org", Kind: "domain", Provider: "omnimail"}); err != nil {
				t.Fatal(err)
			}
			del := true
			v, err := s.StartRebind(ctx, 1, RebindInput{AccountID: id, EmailProvider: "manual", NewEmail: "new@example.org", DeleteOld: &del, AsyncStart: true})
			if err != nil {
				t.Fatal(err)
			}
			waitStart(t, s, v.SessionID, func(v SessionView) bool { return v.State == "awaiting_otp" })
			done, err := s.SubmitOTP(ctx, v.SessionID, 1, "123456")
			if tc.name == "web-security" && (done.State == "reconciling" || done.Upstream == nil || done.Upstream.Verification.Kind != "web" || postRemoval.Load() != 1) {
				t.Fatal("should stop on security checkpoint", done.State, done.ErrorCode, postRemoval.Load())
			}
			if tc.review && err == nil && tc.name != "web-security" {
				done = exhaustBindingChecks(t, s, done)
			}
			if err != nil || (done.State == "done") != tc.wantOK || done.BindingReview != tc.review || adds.Load() != 1 || deletes.Load() != 1 || verifies.Load() != 1 {
				t.Fatal(done.State, done.ErrorCode, done.BindingReview, err, adds.Load(), deletes.Load(), verifies.Load())
			}
			stored, err := s.Get(ctx, v.SessionID, 1)
			if err != nil || stored.BindingReview != tc.review || done.State != stored.State {
				t.Fatal("inconsistent persisted result", err)
			}
			if tc.name == "confirmed-receipt" {
				logs := strings.Join(stored.Logs, "\n")
				if postRemoval.Load() != 0 || !strings.Contains(logs, eventLabels["removal_acknowledged"]) {
					t.Fatalf("expected immediate completion, got %d more requests: %s", postRemoval.Load(), logs)
				}
				for _, step := range []string{"checking_final", "checking_again", "original_removed", "binding_verified"} {
					if strings.Contains(logs, eventLabels[step]) {
						t.Fatalf("redundant step after confirmed removal: %s", step)
					}
				}
			}
			a, state, err := s.accounts.GetCredentialState(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			old, err := s.ListEmailPool(ctx, "gmail")
			if err != nil || len(old) != 1 {
				t.Fatal("missing old address")
			}
			target, err := s.ListEmailPool(ctx, "domain")
			if err != nil || len(target) != 1 {
				t.Fatal("missing target")
			}
			if tc.wantOK {
				if a.Email != "new@example.org" || state["bound_email"] != a.Email || a.Name != a.Email || old[0].AccountID != 0 || old[0].State != "available" || target[0].AccountID != id || target[0].State != "bound" {
					t.Fatal("incomplete local commit")
				}
			} else if a.Email != "selected@gmail.com" || old[0].AccountID != id || target[0].AccountID != 0 {
				t.Fatal("changed local binding without proof")
			}
		})
	}
}

func exhaustBindingChecks(t *testing.T, s *Service, v SessionView) SessionView {
	t.Helper()
	for i := 0; i < 2; i++ {
		if v.State != "reconciling" || len(v.Actions) > 0 {
			t.Fatal("expected a read-only check", v.State, v.ErrorCode)
		}
		session, p, err := s.loadSession(t.Context(), v.SessionID, 1)
		if err != nil {
			t.Fatal(err)
		}
		v, err = s.reconcileBinding(t.Context(), session, p)
		if err != nil {
			t.Fatal(err)
		}
	}
	return v
}

func TestLostRemovalReplyReadOnlyRecovery(t *testing.T) {
	ctx := t.Context()
	var verifies, deletes atomic.Int32
	s, adds := accountFlowFixture(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/ac/api/graphql/" {
			return false
		}
		switch r.FormValue("fb_api_req_friendly_name") {
		case "FXAccountsCenterUnifiedVerifyContactPointMutation":
			verifies.Add(1)
		case "FXAccountsCenterUnifiedDeleteContactPointMutation":
			deletes.Add(1)
			w.Header().Set("Content-Length", "256")
			io.WriteString(w, "{")
			return true
		case "FXAccountsCenterUnifiedContactPointRootQuery":
			if deletes.Load() > 0 {
				io.WriteString(w, `{"data":{"fxcal_settings":{"node":{"all_contact_points":[{"contact_point_type":"EMAIL","normalized_contact_point":"new@example.org","contact_point_status":"CONFIRMED"}]}}}}`)
				return true
			}
		}
		return false
	}, false)
	_, row := awaitRegistration(t, s, StartInput{})
	del := true
	v, err := s.StartRebind(ctx, 1, RebindInput{AccountID: row.AccountID, NewEmail: "new@example.org", EmailProvider: "manual", DeleteOld: &del})
	if err != nil {
		t.Fatal(err)
	}
	v, err = s.SubmitOTP(ctx, v.SessionID, 1, "123456")
	if err != nil || v.State != "reconciling" || len(v.Actions) != 0 {
		t.Fatal(v.State, v.ErrorCode, err)
	}
	session, p, err := s.loadSession(ctx, v.SessionID, 1)
	if err != nil {
		t.Fatal(err)
	}
	v, err = s.reconcileBinding(ctx, session, p)
	if err != nil || v.State != "done" || v.Result == nil || v.Result.BoundEmail != "new@example.org" || adds.Load() != 1 || verifies.Load() != 1 || deletes.Load() != 1 {
		t.Fatal(v.State, v.ErrorCode, err, adds.Load(), verifies.Load(), deletes.Load())
	}
}

// A successful verification can reach a contact list replica one read
// later. A list already missing the original is not a request to delete it
// a second time. Neither scenario should replay the code.
func TestRebindVerificationSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name        string
		wantDeletes int32
		success     bool
	}{
		{"stale target", 1, true},
		{"already removed", 0, true},
		{"original still pending", 0, false},
		{"contact ineligible", 0, false},
		{"wrong receipt", 0, false},
		{"verification refused", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			var verifies, reads, deletes atomic.Int32
			s, adds := accountFlowFixture(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path != "/ac/api/graphql/" {
					return false
				}
				switch r.FormValue("fb_api_req_friendly_name") {
				case "FXAccountsCenterUnifiedVerifyContactPointMutation":
					verifies.Add(1)
					switch tc.name {
					case "wrong receipt":
						io.WriteString(w, `{"data":{"xfb_verify_feta_contact_point":{"success":true,"client_mutation_id":"another"}}}`)
						return true
					case "verification refused":
						io.WriteString(w, `{"data":{"xfb_verify_feta_contact_point":{"success":true,"error_code":100}}}`)
						return true
					}
				case "FXAccountsCenterUnifiedContactPointRootQuery":
					if verifies.Load() == 0 {
						return false
					}
					n := reads.Add(1)
					const old = `{"contact_point_type":"EMAIL","contact_point_status":"CONFIRMED","normalized_contact_point":"selected@gmail.com"}`
					const target = `{"contact_point_type":"EMAIL","contact_point_status":"CONFIRMED","normalized_contact_point":"new@example.org"}`
					var contacts string
					switch tc.name {
					case "contact ineligible":
						io.WriteString(w, `{"data":{"xfb_is_feta_account_eligible_for_flow":false,"fxcal_settings":{"node":{"all_contact_points":[`+old+","+target+`]}}}}`)
						return true
					case "already removed":
						contacts = target
					case "original still pending":
						contacts = target + "," + strings.Replace(old, "CONFIRMED", "PENDING", 1)
					case "stale target":
						if n > 1 {
							return false
						}
						contacts = old + "," + strings.Replace(target, "CONFIRMED", "PENDING", 1)
					default:
						t.Error("contact lookup after failed verification")
						return false
					}
					io.WriteString(w, `{"data":{"fxcal_settings":{"node":{"all_contact_points":[`+contacts+`]}}}}`)
					return true
				case "FXAccountsCenterUnifiedDeleteContactPointMutation":
					deletes.Add(1)
				}
				return false
			}, false)
			_, row := awaitRegistration(t, s, StartInput{})
			del := true
			v, err := s.StartRebind(ctx, 1, RebindInput{AccountID: row.AccountID, NewEmail: "new@example.org", EmailProvider: "manual", DeleteOld: &del})
			if err != nil {
				t.Fatal(err)
			}
			v, err = s.SubmitOTP(ctx, v.SessionID, 1, "123456")
			if err != nil || (v.State == "done") != tc.success || verifies.Load() != 1 || adds.Load() != 1 || deletes.Load() != tc.wantDeletes {
				t.Fatal("unexpected side effects or outcome", v.State, v.ErrorCode, err, verifies.Load(), adds.Load(), deletes.Load())
			}
			if tc.name == "contact ineligible" && (v.State != "blocked" || v.ErrorCode != "accountscenter_rejected" || reads.Load() != 1) {
				t.Fatal("replayed a refused contact query or lost its decision", v.State, v.ErrorCode, reads.Load())
			}
			if tc.name == "wrong receipt" && (v.ErrorCode != "accountscenter_receipt_mismatch" || v.Upstream == nil || !strings.Contains(v.Upstream.Source, "VerifyContactPointMutation")) {
				t.Fatal("lost the cause or response of a conflicting receipt", v.ErrorCode)
			}
			if tc.success && reads.Load() < 2 {
				t.Fatal("accepted an uncorroborated list")
			}
			original, err := s.ListEmailPool(ctx, "gmail")
			if err != nil || len(original) != 1 || (original[0].State == "available") != tc.success {
				t.Fatal("old mailbox not settled by evidence", err)
			}
		})
	}
}
