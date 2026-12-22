package register

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	accountdomain "github.com/chenyme/grok2api/backend/internal/domain/account"
	egressdomain "github.com/chenyme/grok2api/backend/internal/domain/egress"
	infraegress "github.com/chenyme/grok2api/backend/internal/infra/egress"
	"github.com/chenyme/grok2api/backend/internal/infra/security"
)

func TestExistingAccountLoginDoesNotRunRegistrationFlow(t *testing.T) {
	scopes := egressdomain.ExtensionScopes()
	egressdomain.SetExtensionScopes([]egressdomain.Scope{scope})
	t.Cleanup(func() { egressdomain.SetExtensionScopes(scopes) })
	cipher, _ := security.NewCipher(base64.StdEncoding.EncodeToString(make([]byte, 32)))
	var mu sync.Mutex
	var calls []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		calls = append(calls, r.Method+" "+r.URL.Path)
		mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/":
			_, _ = io.WriteString(w, "<html></html>")
		case r.Method == http.MethodPost && r.URL.Path == "/api/auth/native/restart":
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"csrf_token":"csrf-login","saved_accounts":[]}`)
		case r.Method == http.MethodPost && r.URL.Path == "/api/auth/native/send-otp":
			if !strings.Contains(string(body), `"contact_point":"existing@example.com"`) {
				t.Errorf("send-otp body = %s", body)
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"flow":"login","has_muse_account":true}`)
		case r.Method == http.MethodPost && r.URL.Path == "/api/auth/native/confirm-otp":
			_, _ = io.WriteString(w, `{"auth_meta_session":{"frl_access_token":"frl-existing","frl_account_id":"acct-existing"}}`)
		case r.Method == http.MethodPost && r.URL.Path == "/hatch/session/bootstrap/":
			w.Header().Add("Set-Cookie", "hatch_sess=existing-sess; Domain=.muse.ai; Path=/; HttpOnly; Secure")
			w.Header().Add("Set-Cookie", "datr=meta-datr; Domain=.auth.meta.com; Path=/")
			w.Header().Set("Location", "/oidc/callback/")
			w.WriteHeader(http.StatusFound)
		case r.Method == http.MethodGet && r.URL.Path == "/oidc/callback/":
			w.Header().Set("Location", "/access/disclosure")
			w.WriteHeader(http.StatusFound)
		case r.Method == http.MethodGet && r.URL.Path == "/access/disclosure":
			_, _ = io.WriteString(w, `<html>"disclosureText":"ok"</html>`)
		case r.Method == http.MethodGet && r.URL.Path == "/access":
			_, _ = io.WriteString(w, `{"resolvedDestination":"main_app","status":{"ccvStatus":"not_required","isGeoGated":false,"hasHatchAccess":true}}`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/session":
			_, _ = io.WriteString(w, `{"status":"assigned","vm_id":"vm-existing","vm_name":"vm-existing","endpoint_url":"wss://vm-existing.example"}`)
		default:
			t.Errorf("unexpected registration call during login: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	manager := infraegress.NewManager(egressRepositoryStub{}, cipher)
	registrar := NewRegistrar(manager, RegisterConfig{SiteURL: server.URL, BootstrapURL: server.URL + "/hatch/session/bootstrap/", Lang: "zh-CN", Region: "SG"})
	registrar.cookieHost = "muse.ai"
	reg := registrar.NewLoginState(42, "macos-intel", "zh-CN", "SG", 0, "login-1")
	start, err := registrar.StartLogin(context.Background(), reg, "existing@example.com", nil)
	if err != nil || start.Flow != "login" {
		t.Fatalf("StartLogin: %v %#v", err, start)
	}
	result, err := registrar.ConfirmLogin(context.Background(), reg, "123456", nil)
	if err != nil {
		t.Fatalf("ConfirmLogin: %v", err)
	}
	if !result.Existing || result.FrlAccountID != "acct-existing" || result.HatchSess != "existing-sess" || result.VMID != "vm-existing" {
		t.Fatalf("result = %#v", result)
	}
	if !strings.Contains(result.MetaCookiesJSON(), "meta-datr") {
		t.Fatalf("meta cookies = %s", result.MetaCookiesJSON())
	}
	mu.Lock()
	joined := strings.Join(calls, "\n")
	mu.Unlock()
	for _, forbidden := range []string{"/api/auth/native/register-completion", "/api/hatch/accept-tos", "/api/hatch/invite", "/api/hatch/vm/wake", "/api/hatch/invite-code/redeem"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("login called registration endpoint %s: %s", forbidden, joined)
		}
	}
}

func TestExistingAccountLoginRejectsUnregisteredEmail(t *testing.T) {
	scopes := egressdomain.ExtensionScopes()
	egressdomain.SetExtensionScopes([]egressdomain.Scope{scope})
	t.Cleanup(func() { egressdomain.SetExtensionScopes(scopes) })
	cipher, _ := security.NewCipher(base64.StdEncoding.EncodeToString(make([]byte, 32)))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/":
			_, _ = io.WriteString(w, "<html></html>")
		case "/api/auth/native/restart":
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"csrf_token":"csrf-login","saved_accounts":[]}`)
		case "/api/auth/native/send-otp":
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"flow":"register","has_muse_account":false}`)
		case "/api/auth/native/confirm-otp":
			_, _ = io.WriteString(w, `{"registration_state":"completion_required","tos":{"content_version":"v"}}`)
		default:
			t.Errorf("unexpected call %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	manager := infraegress.NewManager(egressRepositoryStub{}, cipher)
	registrar := NewRegistrar(manager, RegisterConfig{SiteURL: server.URL, Lang: "zh-CN", Region: "SG"})
	reg := registrar.NewLoginState(42, "macos-intel", "zh-CN", "SG", 0, "login-2")
	if _, err := registrar.StartLogin(context.Background(), reg, "new@example.com", nil); err != nil {
		t.Fatal(err)
	}
	_, err := registrar.ConfirmLogin(context.Background(), reg, "123456", nil)
	var regErr *RegistrationError
	if !errors.As(err, &regErr) || regErr.Code != "muse_account_not_found" {
		t.Fatalf("err = %#v", err)
	}
}

func TestAccountInviteAndRedeem(t *testing.T) {
	scopes := egressdomain.ExtensionScopes()
	egressdomain.SetExtensionScopes([]egressdomain.Scope{scope})
	t.Cleanup(func() { egressdomain.SetExtensionScopes(scopes) })
	cipher, _ := security.NewCipher(base64.StdEncoding.EncodeToString(make([]byte, 32)))
	var redeemCalls []string
	var creates atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/hatch/invite":
			_, _ = io.WriteString(w, `{"invite_state":"ELIGIBLE"}`)
		case r.Method == http.MethodPost && r.URL.Path == "/api/hatch/invite":
			creates.Add(1)
			_, _ = io.WriteString(w, `{"code":"OWN1","max_uses":5,"use_count":1}`)
		case r.Method == http.MethodPost && r.URL.Path == "/api/hatch/invite-code/redeem":
			var payload map[string]any
			_ = json.Unmarshal(body, &payload)
			redeemCalls = append(redeemCalls, payload["code"].(string))
			if payload["code"] == "USED" {
				_, _ = io.WriteString(w, `{"success":false,"reason":"used_up"}`)
				return
			}
			_, _ = io.WriteString(w, `{"success":true,"redemptionStatus":"redeemed"}`)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	manager := infraegress.NewManager(egressRepositoryStub{}, cipher)
	registrar := NewRegistrar(manager, RegisterConfig{SiteURL: server.URL, Lang: "zh-CN", Region: "SG"})
	registrar.cookieHost = "muse.ai"
	plainJar, _ := json.Marshal([]cookie{{Name: "hatch_sess", Value: "sess", Domain: ".muse.ai", Path: "/"}})
	encrypted, _ := cipher.Encrypt(string(plainJar))
	credential := accountdomain.Credential{ID: 42, Provider: accountdomain.ProviderMuse, Email: "a@example.com", EncryptedAccessToken: encrypted}
	reg, err := registrar.NewAccountState(credential, cipher, "macos-intel", "zh-CN", "SG", 0, "invite-42")
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		info, err := registrar.InviteInfo(t.Context(), reg, nil)
		if err != nil || info["invite_state"] != "ELIGIBLE" || info["own_invite"] != nil || creates.Load() != 0 {
			t.Fatalf("read changed invite state: creates=%d err=%v", creates.Load(), err)
		}
	}
	out, err := registrar.RedeemInvites(context.Background(), reg, []string{"USED", "GOOD"}, nil)
	if err != nil || out.InviteCode != "GOOD" || len(out.Tried) != 2 || strField(out.OwnInvite, "code") != "OWN1" {
		t.Fatalf("RedeemInvites = %#v err=%v", out, err)
	}
	if creates.Load() != 1 || len(redeemCalls) != 2 || redeemCalls[0] != "USED" || redeemCalls[1] != "GOOD" {
		t.Fatalf("redeem calls = %v", redeemCalls)
	}
}

func TestInviteStatusRejectsNonResponses(t *testing.T) {
	r := new(Registrar)
	for _, body := range []string{"", "<html>unavailable</html>", "null", "{}", "[]", `{"invite_state":" "}`, `{"invite_state":42}`, `{"success":false,"invite_state":"ELIGIBLE"}`, `{"error":"rejected","invite_state":"ELIGIBLE"}`} {
		if validInviteStatus(r.jsonBody([]byte(body))) {
			t.Errorf("accepted %s", body)
		}
	}
}

func TestSavedLoginRequiresOneMatchingAccount(t *testing.T) {
	const email = "existing@example.org"
	entry := func(id, address, owner string) any {
		return map[string]any{"account_cuid": id, "email": address, "frl_account_id": owner}
	}
	good := entry("known", email, "owner")
	for _, tc := range []struct {
		items []any
		want  string
	}{
		{nil, ""},
		{[]any{entry("foreign", "other@example.org", "other")}, ""},
		{[]any{entry("conflict", email, "other")}, ""},
		{[]any{entry("unidentified", "", "")}, ""},
		{[]any{map[string]any{"account_cuid": "known", "contact": email}}, "known"},
		{[]any{map[string]any{"account_cuid": "masked", "contact": "e***@example.org", "masked_contact": "e***@example.org"}}, ""},
		{[]any{map[string]any{"account_cuid": "other", "contact": "other@example.org", "email": email, "frl_account_id": "owner"}}, ""},
		{[]any{good, entry("duplicate", email, "owner")}, ""},
		{[]any{entry("other", "other@example.org", "other"), good}, "known"},
	} {
		if got := savedLoginMatch(tc.items, email, "owner"); got != tc.want {
			t.Fatal("incorrect saved account selection")
		}
	}
}
