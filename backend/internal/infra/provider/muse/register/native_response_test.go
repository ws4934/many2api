package register

import (
	"errors"
	"io"
	"net/http"
	"testing"
)

// Registration and login share the native start/dispatch response contract.
func TestNativeStartResponse(t *testing.T) {
	const csrf = `{"csrf_token":"fixture"}`
	const sent = `{"registration_state":"otp_sent","flow":"login","has_muse_account":false}`
	for _, flow := range []string{"register", "login"} {
		for _, tc := range []struct {
			name                          string
			status                        int
			restart, dispatch, code, kind string
		}{
			{"normal", 201, csrf, sent, "", ""},
			{"null hint", 201, csrf, `{"registration_state":"otp_sent","flow":null,"has_muse_account":null}`, "", ""},
			{"framing", 201, "\xef\xbb\xbf for (;;); " + csrf, "\n\ufefffor (;;);" + sent, "", ""},
			{"no challenge", 201, csrf, `{"registration_state":"otp_sent","checkpoint":false,"challenge":false,"error_code":0}`, "", ""},
			{"refused", 201, csrf, `{"registration_state":"otp_sent","error_code":4}`, "muse_send_otp_failed", ""},
			{"active challenge", 201, csrf, `{"registration_state":"otp_sent","challenge":{"type":"sms"}}`, "muse_confirm_challenge", "sms"},
			{"before restart", 403, `{"checkpoint":{"type":"phone_verification"}}`, "", "muse_confirm_challenge", "phone"},
			{"challenge in state", 201, `{"registration_state":"verification_required","verification_type":"device","csrf_token":"fixture"}`, "", "muse_confirm_challenge", "device"},
			{"denied", 201, `{"error":{"code":"DENIED"},"csrf_token":"fixture"}`, "", "muse_request_blocked", ""},
			{"missing", 201, `{}`, "", "muse_restart_invalid", ""},
			{"rate limited", 429, `{"error":"rate limited"}`, "", "muse_restart_failed", ""},
			{"outage", 503, `{"challenge":true}`, "", "muse_restart_failed", ""},
		} {
			t.Run(flow+"/"+tc.name, func(t *testing.T) {
				r := pageTestRegistrar(t, func(w http.ResponseWriter, req *http.Request) {
					switch req.URL.Path {
					case "/":
						io.WriteString(w, "ok")
					case "/api/auth/native/restart":
						w.WriteHeader(tc.status)
						io.WriteString(w, tc.restart)
					case "/api/auth/native/send-otp":
						if tc.dispatch == "" {
							t.Error("unexpected send")
						}
						w.WriteHeader(201)
						io.WriteString(w, tc.dispatch)
					default:
						t.Error("unexpected operation")
					}
				})
				state := r.NewRegistration("test", "", "", "", TaskProxy{})
				state.EmailProvider = "gmail"
				var got *RegisterStartResult
				var err error
				if flow == "login" {
					got, err = r.StartLogin(t.Context(), state, "local@example.org", nil)
				} else {
					got, err = r.Start(t.Context(), state, "local@example.org", nil)
				}
				if tc.code == "" {
					if err != nil || got == nil || got.DispatchPending || !state.OTPSendAttempted {
						t.Fatal("lost dispatch", err)
					}
					return
				}
				var problem *RegistrationError
				if !errors.As(err, &problem) || problem.Code != tc.code || problem.Upstream == nil || problem.Upstream.Status != tc.status || problem.Upstream.Verification.Kind != tc.kind {
					t.Fatal("wrong failure or missing receipt", err)
				}
				if (tc.dispatch != "") != state.OTPSendAttempted {
					t.Fatal("wrong stage")
				}
			})
		}
	}
}

func TestNativeConfirmErrorsHavePriority(t *testing.T) {
	for _, tc := range []struct {
		status     int
		body, code string
	}{
		{500, `{"type":"invalidCode"}`, "muse_confirm_otp_failed"},
		{200, `{"registration_state":"completion_required","error_code":11}`, "muse_confirm_unexpected"},
		{200, `{"registration_state":"completion_required","error_message":"not permitted"}`, "muse_confirm_unexpected"},
		{200, `{"registration_state":"otp_sent","auth_meta_session":{"frl_access_token":"fixture"}}`, "muse_confirm_conflict"},
		{200, `{"auth_meta_session":{"frl_access_token":"fixture","error_code":22}}`, "muse_confirm_unexpected"},
	} {
		r := pageTestRegistrar(t, func(w http.ResponseWriter, req *http.Request) { w.WriteHeader(tc.status); io.WriteString(w, tc.body) })
		reg := r.NewRegistration("test", "", "", "", TaskProxy{})
		_, err := r.confirmOTP(t.Context(), reg, "fixture")
		var problem *RegistrationError
		if !errors.As(err, &problem) || problem.Code != tc.code || reg.Existing {
			t.Errorf("want %s, got %v", tc.code, err)
		}
	}
}
