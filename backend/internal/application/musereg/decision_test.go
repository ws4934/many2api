package musereg

import (
	"io"
	"net/http"
	"testing"
)

func TestNativeDecisionProjection(t *testing.T) {
	for _, tc := range []struct{ step, body, result, kind string }{
		{"send-otp", `{"checkpoint":{"type":"verify"}}`, "checkpoint", "unknown"},
		{"send-otp", `{"registration_state":"blocked"}`, "blocked", ""},
		{"confirm-otp", `{"challenge":"verify"}`, "checkpoint", "unknown"},
		{"confirm-otp", `{"challenge":{"type":"sms_verification"}}`, "checkpoint", "sms"},
		{"confirm-otp", `{"error":{"code":"DENIED"}}`, "blocked", ""},
		{"register-completion", `{"challenge":{"type":"verify"}}`, "checkpoint", "unknown"},
		{"register-completion", `{"registration_state":"rejected"}`, "blocked", ""},
		{"confirm-otp", `not-json`, "failed", ""},
	} {
		t.Run(tc.step+"/"+tc.result+"/"+tc.kind, func(t *testing.T) {
			s, changes := registrationFixtureWithOverride(t, "main_app", func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Path != "/api/auth/native/"+tc.step {
					return false
				}
				io.WriteString(w, tc.body)
				return true
			})
			ctx := t.Context()
			batch, err := s.StartBatch(ctx, 1, BatchInput{UsePool: true})
			if err != nil {
				t.Fatal(err)
			}
			batch = waitBatch(t, s, batch.ID)
			item := batch.Items[0]
			rec, err := s.Record(ctx, 1, item.SessionID)
			if err != nil {
				t.Fatal(err)
			}
			if item.RegistrationResult != tc.result || rec.Status != tc.result || rec.ErrorCode == "" || rec.ErrorCode != item.ErrorCode || len(item.Actions) != 0 || changes.Load() != 0 {
				t.Fatal(item, rec.Status, rec.ErrorCode)
			}
			assertNoLocalAccount(t, s, rec)
			stats, err := s.RegistrationStats(ctx)
			if err != nil || stats.Totals.Total != 1 || stats.Totals.Unsuccessful != 1 {
				t.Fatal(stats.Totals, err)
			}
			rows, err := s.ListEmailPool(ctx, "gmail")
			if err != nil || len(rows) != 1 || rows[0].State != "review" {
				t.Fatal(rows, err)
			}
			switch tc.result {
			case "checkpoint":
				if rec.Upstream == nil || rec.VerificationKind != tc.kind || item.Upstream == nil || rec.VerificationKind != item.Upstream.Verification.Kind {
					t.Fatal("native verification details missing", rec.ErrorCode, rec.VerificationKind)
				}
				if rec.Upstream.Source != "POST /api/auth/native/"+tc.step {
					t.Fatal("missing verification source", rec.Upstream.Source)
				}
				if stats.Totals.Checkpoints != 1 || batch.WaitingAccess != 1 || rows[0].LastError != "checkpoint" {
					t.Fatal(stats.Totals, batch, rows)
				}
			case "blocked":
				if stats.Totals.Blocked != 1 || batch.Blocked != 1 || rows[0].LastError != "blocked" {
					t.Fatal(stats.Totals, batch, rows)
				}
			case "failed":
				if stats.Totals.Failures != 1 || batch.Failed != 1 {
					t.Fatal(stats.Totals, batch)
				}
			}
		})
	}
}
