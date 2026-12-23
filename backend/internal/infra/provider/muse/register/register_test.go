package register

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	egressdomain "github.com/chenyme/grok2api/backend/internal/domain/egress"
	infraegress "github.com/chenyme/grok2api/backend/internal/infra/egress"
	"github.com/chenyme/grok2api/backend/internal/infra/security"
)

func TestRegistrationFlowWithFakeServer(t *testing.T) {
	scopes := egressdomain.ExtensionScopes()
	egressdomain.SetExtensionScopes([]egressdomain.Scope{scope})
	t.Cleanup(func() { egressdomain.SetExtensionScopes(scopes) })
	cipher, err := security.NewCipher(base64.StdEncoding.EncodeToString(make([]byte, 32)))
	if err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var calls []string
	var confirmCookie string
	var accessReads atomic.Int32
	disclosureHTML := `self.__next_f.push([1,"{\"disclosureText\":\"同意条款\",\"disclosureVersion\":\"HATCH_ROW_v0\"}"])`
	accessHTML := `self.__next_f.push([1,"{\"resolvedDestination\":\"activation\",\"status\":{\"waitlistStatus\":\"waitlisted\",\"ccvStatus\":\"not_required\",\"isGeoGated\":false,\"hasHatchAccess\":true,\"nested\":{\"x\":1}}}"])`

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		calls = append(calls, r.Method+" "+r.URL.Path)
		mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/":
			w.Header().Set("Set-Cookie", "datr=datr1; Domain=.muse.ai; Path=/")
			_, _ = io.WriteString(w, "<html></html>")
		case r.Method == http.MethodPost && r.URL.Path == "/api/auth/native/restart":
			if r.Header.Get("X-Hatch-Waterfall-Id") == "" || string(body) != "{}" {
				t.Errorf("restart request invalid: wf=%q body=%q", r.Header.Get("X-Hatch-Waterfall-Id"), body)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"csrf_token":"csrf1","saved_accounts":[],"tos":{"content_version":"tos_v1"}}`)
		case r.Method == http.MethodPost && r.URL.Path == "/api/auth/native/send-otp":
			if r.Header.Get("X-Hatch-CSRF-Token") != "csrf1" || r.Header.Get("X-Hatch-Waterfall-Id") == "" || r.Header.Get("X-Hatch-Caa-Reg-Entry-Point") != "login_home" {
				t.Errorf("send-otp auth headers missing: %v", r.Header)
			}
			var payload map[string]any
			_ = json.Unmarshal(body, &payload)
			if payload["contact_point"] != "test@example.com" || payload["region"] != "SG" {
				t.Errorf("send-otp body = %s", body)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"registration_state":"otp_sent","flow":"register","has_muse_account":false}`)
		case r.Method == http.MethodPost && r.URL.Path == "/api/auth/native/confirm-otp":
			var payload map[string]any
			_ = json.Unmarshal(body, &payload)
			if payload["otp_code"] != "123456" || payload["supports_muse_link_transparency"] != true || payload["security_key_related_origins"] != true {
				t.Errorf("confirm-otp body = %s", body)
			}
			_, _ = io.WriteString(w, `{"registration_state":"completion_required","tos":{"content_version":"tos_dynamic"}}`)
		case r.Method == http.MethodPost && r.URL.Path == "/api/auth/native/register-completion":
			var payload map[string]any
			_ = json.Unmarshal(body, &payload)
			if payload["tos_content_version"] != "tos_dynamic" || payload["first_name"] != "Daniel" || payload["last_name"] != "Brooks" || payload["date_of_birth"] != "1991-06-12" {
				t.Errorf("register-completion body = %s", body)
			}
			w.Header().Add("Set-Cookie", "hatch_sess=sess123; Domain=.muse.ai; Path=/; HttpOnly; Secure")
			w.Header().Add("Set-Cookie", "hatch_native_auth_temp=; Max-Age=0; Domain=.muse.ai; Path=/")
			_, _ = io.WriteString(w, `{"auth_meta_session":{"frl_access_token":"frl1","frl_account_id":"acct1"}}`)
		case r.Method == http.MethodPost && r.URL.Path == "/hatch/session/bootstrap/":
			if !strings.Contains(r.Header.Get("Cookie"), "hatch_sess=sess123") {
				t.Errorf("bootstrap missing hatch_sess cookie: %q", r.Header.Get("Cookie"))
			}
			if !strings.Contains(string(body), "frl_access_token=frl1") {
				t.Errorf("bootstrap body = %q", body)
			}
			w.Header().Add("Set-Cookie", "datr=meta-datr; Domain=.auth.meta.com; Path=/")
			w.Header().Set("Location", "/oidc/callback/?code=x")
			w.WriteHeader(http.StatusFound)
		case r.Method == http.MethodGet && r.URL.Path == "/oidc/callback/":
			w.Header().Set("Location", "/access/disclosure")
			w.WriteHeader(http.StatusFound)
		case r.Method == http.MethodGet && r.URL.Path == "/access/disclosure":
			_, _ = io.WriteString(w, disclosureHTML)
		case r.Method == http.MethodPost && r.URL.Path == "/api/auth/save-account":
			_, _ = io.WriteString(w, `{"saved":true}`)
		case r.Method == http.MethodGet && r.URL.Path == "/access":
			if accessReads.Add(1) == 1 {
				_, _ = io.WriteString(w, accessHTML)
			} else {
				_, _ = io.WriteString(w, `{"resolvedDestination":"product","status":{"hasHatchAccess":true,"isTosAccepted":true}}`)
			}
		case r.Method == http.MethodPost && r.URL.Path == "/api/hatch/accept-tos":
			if r.Header.Get("Referer") != serverURL(r)+"/access/disclosure" {
				t.Errorf("accept-tos referer = %q", r.Header.Get("Referer"))
			}
			var payload map[string]any
			_ = json.Unmarshal(body, &payload)
			if payload["disclosure_text"] != "同意条款" || payload["disclosure_version"] != "HATCH_ROW_v0" {
				t.Errorf("accept-tos body = %s", body)
			}
			_, _ = io.WriteString(w, `{"success":true}`)
		case r.Method == http.MethodPost && r.URL.Path == "/api/hatch/stateful-sharing":
			_, _ = io.WriteString(w, `{"enabled":false}`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/session":
			mu.Lock()
			confirmCookie = r.Header.Get("Cookie")
			mu.Unlock()
			_, _ = io.WriteString(w, `{"status":"assigned","vm_id":"vm-1","vm_name":"vm-1","endpoint_url":"wss://vm-1.metaaivm.com/"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/api/hatch/vm/wake":
			var payload map[string]any
			_ = json.Unmarshal(body, &payload)
			if payload["vm_id"] != "vm-1" || payload["wake_trigger"] != "mount" {
				t.Errorf("wake body = %s", body)
			}
			_, _ = io.WriteString(w, `{"status":"wake_requested"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/api/hatch/token":
			_, _ = io.WriteString(w, `{"token":"tok"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/hatch/invite":
			_, _ = io.WriteString(w, `{"invite_state":"ELIGIBLE"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/api/hatch/invite-code/redeem":
			var payload map[string]any
			_ = json.Unmarshal(body, &payload)
			switch payload["code"] {
			case "USED":
				_, _ = io.WriteString(w, `{"success":false,"reason":"used_up"}`)
			case "GOOD":
				_, _ = io.WriteString(w, `{"success":true,"redemptionStatus":"redeemed","waitlistStatus":null}`)
			default:
				_, _ = io.WriteString(w, `{"success":false,"reason":"invalid"}`)
			}
		case r.Method == http.MethodPost && r.URL.Path == "/api/hatch/invite":
			_, _ = io.WriteString(w, `{"code":"OWN1","max_uses":3,"use_count":0}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.String())
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	manager := infraegress.NewManager(egressRepositoryStub{}, cipher)
	registrar := NewRegistrar(manager, RegisterConfig{SiteURL: server.URL, BootstrapURL: server.URL + "/hatch/session/bootstrap/", Lang: "zh-CN", Region: "SG"})
	registrar.cookieHost = "muse.ai"
	reg := registrar.NewRegistration("session-1", "", "zh-CN", "SG", TaskProxy{})
	var logs []string
	logFn := func(s string) { logs = append(logs, s) }
	start, err := registrar.Start(context.Background(), reg, "test@example.com", logFn)
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if start.Flow != "register" || start.HasMuseAccount {
		t.Fatalf("start = %#v", start)
	}
	result, err := registrar.ConfirmAndComplete(context.Background(), reg, "123456", RegistrationProfile{FirstName: "Daniel", LastName: "Brooks", DateOfBirth: "1991-06-12"}, []string{"USED", "GOOD"}, logFn)
	if err != nil {
		t.Fatalf("ConfirmAndComplete: %v logs=%v", err, logs)
	}
	if reg.Outcome != "PRODUCT" || accessReads.Load() != 3 {
		t.Fatal("expected status reads before and after terms, then after redemption", reg.Outcome, accessReads.Load())
	}
	if result.FrlAccountID != "acct1" || result.VMID != "vm-1" || result.HatchSess != "sess123" || result.OwnInviteCode != "OWN1" || result.OwnInviteRemaining != 3 || result.InviteCode != "GOOD" {
		t.Fatalf("result = %#v", result)
	}
	if len(result.InviteTried) != 2 || result.InviteTried[0].Reason != "used_up" || !result.InviteTried[1].OK {
		t.Fatalf("invite tried = %#v", result.InviteTried)
	}
	if len(result.Cookies) == 0 || cookieValue(result.Cookies, "hatch_sess") != "sess123" {
		t.Fatalf("result cookies = %#v", result.Cookies)
	}
	if metaJSON := result.MetaCookiesJSON(); !strings.Contains(metaJSON, "meta-datr") {
		t.Fatalf("result meta cookies = %s", metaJSON)
	}
	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(confirmCookie, "hatch_sess=sess123") {
		t.Fatalf("later request cookie = %q", confirmCookie)
	}
	// Ensure the native auth temp cookie was cleared by Max-Age=0.
	for _, c := range reg.Cookies {
		if c.Name == "hatch_native_auth_temp" {
			t.Fatalf("hatch_native_auth_temp was not cleared: %#v", c)
		}
	}
}

func timeNowForTest() time.Time { return time.Now() }

func serverURL(r *http.Request) string {
	return "http://" + r.Host
}

func TestApplyRegistrationSetCookiesHostOnlyAndDeletion(t *testing.T) {
	now := timeNowForTest()
	jar := applyRegistrationSetCookies(nil, []string{
		"__Host-hatch_one_tap=v1; Path=/; Secure; HttpOnly",
		"hatch_sess=old; Domain=.muse.ai; Path=/",
	}, "muse.ai", now)
	if len(jar) != 2 {
		t.Fatalf("jar = %#v", jar)
	}
	jar = applyRegistrationSetCookies(jar, []string{
		"hatch_sess=; Max-Age=0; Domain=.muse.ai; Path=/",
		"hatch_sess=new; Domain=.muse.ai; Path=/",
	}, "muse.ai", now)
	if got := cookieValue(jar, "hatch_sess"); got != "new" {
		t.Fatalf("hatch_sess = %q jar=%#v", got, jar)
	}
	jar = applyRegistrationSetCookies(jar, []string{"__Host-hatch_one_tap=; Max-Age=0; Path=/"}, "muse.ai", now)
	for _, c := range jar {
		if c.Name == "__Host-hatch_one_tap" {
			t.Fatalf("host-only cookie not deleted: %#v", c)
		}
	}
}

func TestParseAccessStatusNestedAndDisclosure(t *testing.T) {
	html := `{\"resolvedDestination\":\"waitlist\",\"status\":{\"ccvStatus\":\"not_required\",\"nested\":{\"a\":1},\"hasHatchAccess\":true}}`
	dest, status := parseAccessStatus(html)
	if dest != "waitlist" || status["ccvStatus"] != "not_required" || status["hasHatchAccess"] != true {
		t.Fatalf("parseAccessStatus = %q %#v", dest, status)
	}
	nested, ok := status["nested"].(map[string]any)
	if !ok || nested["a"] != float64(1) {
		t.Fatalf("nested status = %#v", status["nested"])
	}
	text, version := parseDisclosure(`{\"disclosureText\":\"继续即表示同意\",\"disclosureVersion\":\"HATCH_ROW_v0\"}`)
	if text != "继续即表示同意" || version != "HATCH_ROW_v0" {
		t.Fatalf("disclosure = %q %q", text, version)
	}
}

func TestParseRegistrationCookiesJSON(t *testing.T) {
	// cookie fields match the Cookie-Editor export shape used by the account store.
	raw, _ := json.Marshal([]cookie{{Name: "hatch_sess", Value: "sess", Domain: ".muse.ai", Path: "/"}})
	if !strings.Contains(string(raw), `"name":"hatch_sess"`) {
		t.Fatalf("cookie json = %s", raw)
	}
}

func TestAccessOutcome(t *testing.T) {
	for _, tc := range []struct {
		dest   string
		status map[string]any
		want   string
	}{
		{"main_app", map[string]any{"hasHatchAccess": true}, "PRODUCT"},
		{"product", nil, "PRODUCT"},
		{"product", map[string]any{"hasHatchAccess": false}, "FAIL"},
		{"waitlist_joined", nil, "WAITLIST"},
		{"waitlist", map[string]any{"hasHatchAccess": true}, "WAITLIST"},
		{"activation", map[string]any{"waitlistStatus": "waitlisted", "hasHatchAccess": true}, "WAITLIST"},
		{"activation", map[string]any{"waitlistStatus": "waitlisted", "waitlistAvailable": false, "hasHatchAccess": true}, "FAIL"},
		{"main_app", map[string]any{"waitlistStatus": "waitlisted", "waitlistAvailable": false, "hasHatchAccess": true}, "PRODUCT"},
		{"checkpoint", nil, "AGE_CHECKPOINT"},
		{"activation", map[string]any{"ccvStatus": "ccv_required", "hasHatchAccess": true}, "AGE_CHECKPOINT"},
		{"main_app", map[string]any{"isGeoGated": true}, "FAIL"},
		{"", nil, "FAIL"},
		{"unknown", map[string]any{"hasHatchAccess": true}, "FAIL"},
		{"product", map[string]any{"hasHatchAccess": "false"}, "FAIL"},
	} {
		if got := accessOutcome(tc.dest, tc.status); string(got) != tc.want {
			t.Errorf("dest=%s: got %q want %q", tc.dest, got, tc.want)
		}
	}
}

func TestAccessSnapshotMustBeSelfContained(t *testing.T) {
	for _, body := range []string{
		`{"resolvedDestination":"product"} {"status":{"hasHatchAccess":true}}`,
		`{"resolvedDestination":"product","status":{"hasHatchAccess":true}`,
		`{"resolvedDestination":"product","status":{"unrelated":true}}`,
		`{"resolvedDestination":"product","status":{"hasHatchAccess":true,"isGeoGated":"false"}}`,
		`{"resolvedDestination":"unknown","status":{"hasHatchAccess":true}}`,
	} {
		if validAccessSnapshot(parseAccessStatus(body)) {
			t.Fatal("accepted malformed or unrelated fields", body)
		}
	}
	dest, status := parseAccessStatus(`<html>1:{"status":{"hasHatchAccess":true},"nested":{"v":"} \" {"},"resolvedDestination":"product"}</html>`)
	if dest != "product" || !validAccessSnapshot(dest, status) {
		t.Fatal("status preceding destination was lost")
	}
}

func TestOTPDispatchSeparatesReceiptFromRouting(t *testing.T) {
	for _, tc := range []struct {
		body string
		sent bool
	}{
		{`{"registration_state":"otp_sent","flow":"login","has_muse_account":false}`, true},
		{`{"registration_state":"otp_sent","flow":"register","has_muse_account":true}`, true},
		{`{"registration_state":"otp_sent","flow":null}`, true},
		{`{"flow":"login"}`, true},
		{`{"flow":"login","has_muse_account":false}`, false},
		{`{"registration_state":"otp_sent","flow":"login","has_muse_account":false,"success":false}`, false},
		{`{"registration_state":"otp_sent","otp_sent":false}`, false},
		{`{"registration_state":"otp_sent","error_code":42}`, false},
		{`{"registration_state":"otp_sent","checkpoint":{"type":"verification"}}`, false},
		{`{"registration_state":"otp_sent","has_muse_account":"false"}`, false},
		{`{"registration_state":"blocked","flow":"login"}`, false},
	} {
		var out map[string]any
		if err := json.Unmarshal([]byte(tc.body), &out); err != nil {
			t.Fatal(err)
		}
		if got := validOTPDispatch(out); got != tc.sent {
			t.Errorf("validOTPDispatch(%s) = %v, want %v", tc.body, got, tc.sent)
		}
	}
}

func TestActivationWithStaleWaitlistNeedsTerms(t *testing.T) {
	status := map[string]any{
		"ccvStatus": "not_required", "hasClearedAcquisition": true,
		"hasCompletedActivation": false, "hasHatchAccess": true,
		"hasProvisionedVm": false, "hasRedeemedInviteCode": false,
		"inviteCodeEntryAvailable": false, "isGeoGated": false,
		"isNdaRequired": false, "isTosAccepted": false,
		"isVmTypeSelectionRequired": false, "requiresName": false,
		"waitlistAvailable": false, "waitlistStatus": "waitlisted",
	}
	page := accessDocument{destination: "activation", status: status, missing: false}
	if !page.needsTerms() {
		t.Fatal("activation with stale waitlistStatus was not treated as terms")
	}
	status["isTosAccepted"] = true
	if !page.pendingWorkspace() {
		t.Fatal("accepted activation with stale waitlistStatus was not pending workspace")
	}
}

func TestNewRegistrationUsesUniqueBrowserIdentity(t *testing.T) {
	r := &Registrar{}
	first := r.NewRegistration("one", "", "", "", TaskProxy{})
	second := r.NewRegistration("two", "", "", "", TaskProxy{})
	if first.IdentityKey == "" || second.IdentityKey == "" || first.IdentityKey == second.IdentityKey {
		t.Fatalf("identities are not unique: %q %q", first.IdentityKey, second.IdentityKey)
	}
	if _, ok := identityByKey(first.IdentityKey); !ok {
		t.Fatalf("generated identity is not parseable: %q", first.IdentityKey)
	}
	if first.IdentityKey == "windows-10" || first.IdentityKey == "macos-arm" {
		t.Fatalf("new registration got a legacy shared identity: %q", first.IdentityKey)
	}
}
