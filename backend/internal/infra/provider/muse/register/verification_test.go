package register

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

func TestAccessVerificationEvidence(t *testing.T) {
	for _, tc := range []struct{ dest, status, kind, field, result string }{
		{"checkpoint", `{"ccvStatus":"ccv_required"}`, "ccv", "status.ccvStatus", "checkpoint"},
		{"ccv", `{}`, "ccv", "resolvedDestination", "checkpoint"},
		{"checkpoint", `{"isFaceVerificationRequired":true,"ccvStatus":"required"}`, "face", "status.isFaceVerificationRequired", "face"},
		{"checkpoint", `{"checkpointType":"age"}`, "age", "status.checkpointType", "age"},
		{"age_gate", `{}`, "age", "resolvedDestination", "age"},
		{"checkpoint", `{"checkpointType":"unfamiliar_check"}`, "other", "status.checkpointType", "checkpoint"},
		{"checkpoint", `{"ccvStatus":"not_required"}`, "unknown", "resolvedDestination", "checkpoint"},
		{"main_app", `{"hasHatchAccess":true,"ccvStatus":"not_required"}`, "", "", ""},
		{"waitlist", `{"hasHatchAccess":false,"ccvStatus":"required"}`, "ccv", "status.ccvStatus", "checkpoint"},
	} {
		var status map[string]any
		if err := json.Unmarshal([]byte(tc.status), &status); err != nil {
			t.Fatal(err)
		}
		v := accessVerification(tc.dest, status)
		if v.Kind != tc.kind || v.Field != tc.field || checkpointType(tc.dest, status) != tc.result {
			t.Fatal(tc.dest, tc.status, v)
		}
	}
}

func TestAccessReceiptIncludesDecisionButNotHTML(t *testing.T) {
	const object = `{"result":"blocked","resolutionMode":"case","resolvedDestination":"checkpoint","status":{"ccvStatus":"ccv_required","detail":{"number":12345678901234567891},"csrf_token":"secret-marker"}}`
	segment, _ := json.Marshal("q:" + object)
	page := `<!doctype html><html><script>self.__next_f.push([1,` + string(segment) + `])</script><p>do-not-store</p></html>`
	for _, tc := range []struct {
		body, content string
		extracted     bool
	}{
		{page, "text/html; charset=utf-8", true},
		{`{"outer":true,"access":` + object + `}`, "application/json", false},
		{object, "text/html", false},
	} {
		dest, status, raw := parseAccessSnapshot(tc.body)
		resp := &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {tc.content}, "X-Request-Id": {"request-id"}, "Set-Cookie": {"cookie-marker"}}}
		u := accessReceipt(resp, []byte(tc.body), raw)
		u.Verification = accessVerification(dest, status)
		got := u.Safe()
		if got.Format != "json" || got.Extracted != tc.extracted || got.Source != "GET /access" || got.Verification.Value != "ccv_required" || !strings.Contains(got.Headers, "request-id") || !strings.Contains(got.Body, "resolutionMode") || !strings.Contains(got.Body, "12345678901234567891") {
			t.Fatal("incomplete access receipt", got.Format, got.Verification)
		}
		if strings.Contains(tc.body, "outer") != strings.Contains(got.Body, "outer") {
			t.Error("lost direct JSON wrapper")
		}
		encoded, _ := json.Marshal(got)
		for _, forbidden := range []string{"self.__next_f", "do-not-store", "cookie-marker", "secret-marker"} {
			if strings.Contains(string(encoded), forbidden) {
				t.Error("retained non-decision data", forbidden)
			}
		}
	}
}

func TestNativeVerificationEvidence(t *testing.T) {
	for _, tc := range []struct{ body, kind, field, value string }{
		{`{"challenge":{"type":"sms"}}`, "sms", "challenge.type", "sms"},
		{`{"checkpoint":"face_verification"}`, "face", "checkpoint", "face_verification"},
		{`{"challenge":"verify","checkpoint":{"method":"2fa"}}`, "twoFactor", "checkpoint.method", "2fa"},
		{`{"challenge":{"type":"custom_step"}}`, "other", "challenge.type", "custom_step"},
		{`{"challenge":true}`, "unknown", "challenge", "true"},
		{`{"challenge":true,"challenge_type":"phone"}`, "phone", "challenge_type", "phone"},
		{`{"checkpoint":{"checkpointType":"device_verification"}}`, "device", "checkpoint.checkpointType", "device_verification"},
		{`{"challenge":{"type":"<script>ignore()</script>"}}`, "unknown", "", ""},
	} {
		req, _ := http.NewRequest("POST", "https://example.test/api/auth/native/select-account?code=private", nil)
		resp := &http.Response{Request: req, StatusCode: 200}
		u := regErr(409, "muse_confirm_challenge", "", false).withResponse(resp, []byte(tc.body)).Upstream
		if u.Source != "POST /api/auth/native/select-account" || u.Verification != (Verification{tc.kind, tc.field, tc.value}) {
			t.Fatal(tc.kind, u.Verification)
		}
		got := *u
		got.Verification = Verification{}
		got.RecoverVerification("muse_confirm_challenge")
		if got.Verification != u.Verification {
			t.Error("lost legacy evidence")
		}
	}
}

func TestWebCheckpointNeedsTypedDecision(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{"problem", 403, `{"type":"checkpointRequired","status":403}`, true},
		{"no status field", 403, `{"type":"checkpointRequired"}`, true},
		{"wrapped", 200, `{"type":"checkpointRequired","status":403}`, true},
		{"no decision", 200, `{"type":"checkpointRequired"}`, false},
		{"URL only", 403, `{"checkpoint_url":"https://auth.meta.com/checkpoints/123/"}`, false},
		{"message only", 403, `{"title":"Checkpoint required","type":"denied"}`, false},
		{"different failure", 403, `{"type":"checkpointRequired","status":500}`, false},
		{"server failed", 503, `{"type":"checkpointRequired","status":403}`, false},
		{"throttled", 429, `{"type":"checkpointRequired","status":403}`, false},
		{"unrelated", 403, `{"payload":{"type":"checkpointRequired","status":403}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			receipt := upstreamResponse(tc.status, []byte(tc.body))
			receipt.RecoverVerification("muse_accept_tos_failed")
			if webCheckpoint(tc.status, []byte(tc.body)) != tc.want || (receipt.Verification.Kind == "web") != tc.want {
				t.Fatal("incorrect classification")
			}
		})
	}
}

func TestInviteStopsAtWebCheckpoint(t *testing.T) {
	for _, afterRedeem := range []bool{false, true} {
		var calls atomic.Int32
		r := pageTestRegistrar(t, func(w http.ResponseWriter, req *http.Request) {
			n := calls.Add(1)
			if afterRedeem && n == 1 {
				io.WriteString(w, `{"success":true}`)
				return
			}
			w.WriteHeader(403)
			io.WriteString(w, `{"type":"checkpointRequired","status":403}`)
		})
		reg := r.NewRegistration("fixture", "", "", "", TaskProxy{})
		_, err := r.RedeemInvites(t.Context(), reg, []string{"first", "second"}, nil)
		if !verificationStop(err) || (!afterRedeem && calls.Load() != 1) || (afterRedeem && calls.Load() != 2) {
			t.Fatal("continued past checkpoint", calls.Load(), err)
		}
	}
}
