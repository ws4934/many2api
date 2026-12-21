package musereg

import (
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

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
				if done.State != "failed" || !removed.Load() && scenario != "partial_before_remove" || after.Email != old.Email || snapshotCredential(after) != snapshotCredential(old) {
					t.Fatal("accepted incomplete contacts", done.State, done.ErrorCode)
				}
				return
			}
			if done.State != "done" || done.Result == nil || done.Result.KeptOldEmail == deleteOld || after.Email != "new@example.org" || after.EncryptedAccessToken == old.EncryptedAccessToken || after.EncryptedRefreshToken == old.EncryptedRefreshToken {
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
