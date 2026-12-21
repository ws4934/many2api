package register

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	accountdomain "github.com/chenyme/grok2api/backend/internal/domain/account"
	egressdomain "github.com/chenyme/grok2api/backend/internal/domain/egress"
	infraegress "github.com/chenyme/grok2api/backend/internal/infra/egress"
	"github.com/chenyme/grok2api/backend/internal/infra/security"
)

func TestAccountsCenterRebindFlowWithFakeServer(t *testing.T) {
	scopes := egressdomain.ExtensionScopes()
	egressdomain.SetExtensionScopes([]egressdomain.Scope{scope})
	t.Cleanup(func() { egressdomain.SetExtensionScopes(scopes) })
	cipher, err := security.NewCipher(base64.StdEncoding.EncodeToString(make([]byte, 32)))
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var graphqlOps []string
	var addVars, verifyVars, deleteVars map[string]any
	verified := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/hatch/session/bootstrap/":
			if !strings.Contains(string(body), "frl_access_token=frl-test") {
				t.Errorf("bootstrap body = %q", body)
			}
			http.Redirect(w, r, "/oidc/callback/", http.StatusFound)
		case r.Method == http.MethodGet && r.URL.Path == "/oidc/callback/":
			http.Redirect(w, r, "/access/disclosure", http.StatusFound)
		case r.Method == http.MethodGet && r.URL.Path == "/access/disclosure":
			_, _ = io.WriteString(w, `<html>{"disclosureText":"ok","disclosureVersion":"HATCH_ROW_v0"}</html>`)
		case r.Method == http.MethodGet && r.URL.Path == "/ac/":
			if !strings.Contains(r.Header.Get("Cookie"), "datr=") {
				t.Errorf("accountscenter bootstrap missing meta cookie: %q", r.Header.Get("Cookie"))
			}
			_, _ = io.WriteString(w, `<html><script>"LSD",[],{"token":"lsd1"};"DTSGInitialData",[],{"token":"dtsg1"};"server_revision":123;"spin_b":"trunk";"spin_t":456;"haste_session":"hs1";"__s":"s1";"__hsi":"hsi1";"__dyn":"dyn1";"__csr":"csr1"</script></html>`)
		case r.Method == http.MethodPost && r.URL.Path == "/ac/api/graphql/":
			form, _ := url.ParseQuery(string(body))
			op := form.Get("fb_api_req_friendly_name")
			mu.Lock()
			graphqlOps = append(graphqlOps, op)
			mu.Unlock()
			var vars map[string]any
			_ = json.Unmarshal([]byte(form.Get("variables")), &vars)
			switch op {
			case "FXAccountsCenterUnifiedAddContactPointMutation":
				addVars = vars
				_, _ = io.WriteString(w, `{"data":{"xfb_add_feta_contact_point":{"success":true,"error_text":""}}}`)
			case "FXAccountsCenterUnifiedVerifyContactPointMutation":
				verifyVars = vars
				verified = true
				_, _ = io.WriteString(w, `{"data":{"xfb_verify_feta_contact_point":{"success":true,"error_text":""}}}`)
			case "FXAccountsCenterUnifiedDeleteContactPointMutation":
				deleteVars = vars
				_, _ = io.WriteString(w, `{"data":{"xfb_delete_feta_contact_point":{"success":true,"error_text":""}}}`)
			case "FXAccountsCenterUnifiedContactPointRootQuery":
				mu.Lock()
				done := verified
				mu.Unlock()
				contacts := []string{"other@example.com"}
				if deleteVars == nil {
					contacts = append(contacts, "old@example.com")
				}
				if done {
					contacts = append(contacts, "new@vlcase.com")
				}
				var points []map[string]string
				for _, email := range contacts {
					points = append(points, map[string]string{"contact_point_type": "EMAIL", "normalized_contact_point": email, "contact_point_status": "CONFIRMED"})
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"fxcal_settings": map[string]any{"node": map[string]any{"all_contact_points": points}}}})
			default:
				_, _ = io.WriteString(w, `{"data":{}}`)
			}
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	manager := infraegress.NewManager(egressRepositoryStub{}, cipher)
	registrar := NewRegistrar(manager, RegisterConfig{SiteURL: server.URL, BootstrapURL: server.URL + "/hatch/session/bootstrap/", Lang: "zh-CN", Region: "SG"})
	registrar.accountsCenterURL = server.URL + "/ac"
	registrar.cookieHost = "muse.ai"
	plainJar, _ := json.Marshal([]cookie{
		{Name: "hatch_sess", Value: "sess", Domain: ".muse.ai", Path: "/"},
		{Name: "datr", Value: "meta-datr", Domain: ".auth.meta.com", Path: "/"},
	})
	encrypted, err := cipher.Encrypt(string(plainJar))
	if err != nil {
		t.Fatal(err)
	}
	credential := accountdomain.Credential{ID: 9, Provider: accountdomain.ProviderMuse, Email: "old@example.com", EncryptedAccessToken: encrypted}
	reg, err := registrar.NewRebindState(credential, cipher, "frl-test", "", "macos-intel", "zh-CN", "SG", 0, "rebind-session")
	if err != nil {
		t.Fatal(err)
	}
	var logs []string
	logFn := func(s string) { logs = append(logs, s) }
	if err := registrar.StartRebind(context.Background(), reg, "old@example.com", "new@vlcase.com", "SG", logFn); err != nil {
		t.Fatalf("StartRebind: %v logs=%v", err, logs)
	}
	result, err := registrar.CompleteRebind(context.Background(), reg, "123456", logFn)
	if err != nil {
		t.Fatalf("CompleteRebind: %v logs=%v", err, logs)
	}
	if result.BoundEmail != "new@vlcase.com" || result.OldEmail != "old@example.com" || result.NewEmail != "new@vlcase.com" {
		t.Fatalf("result = %#v", result)
	}
	if addVars["contact_point"] != "new@vlcase.com" || addVars["country"] != "SG" {
		t.Fatalf("add vars = %#v", addVars)
	}
	if verifyVars["pin_code"] != "123456" || verifyVars["contact_point_source"] != "fx_settings" {
		t.Fatalf("verify vars = %#v", verifyVars)
	}
	wantDeleteID := base64.StdEncoding.EncodeToString([]byte("old@example.com"))
	if deleteVars["contact_point_id"] != wantDeleteID {
		t.Fatalf("delete vars = %#v want id %s", deleteVars, wantDeleteID)
	}
	mu.Lock()
	ops := append([]string(nil), graphqlOps...)
	mu.Unlock()
	joined := strings.Join(ops, ",")
	for _, op := range []string{"FXAccountsCenterUnifiedContactPointRootQuery", "useFXSettingsUpdateReviewTimesMutation", "FXAccountsCenterUnifiedAddContactPointQuery", "FXAccountsCenterUnifiedAddContactPointMutation", "FXAccountsCenterUnifiedVerifyContactPointMutation", "FXAccountsCenterUnifiedDeleteContactPointMutation"} {
		if !strings.Contains(joined, op) {
			t.Fatalf("graphql ops = %v missing %s", ops, op)
		}
	}
}

func TestRebindWithMetaSessionCookiesWithoutFRL(t *testing.T) {
	scopes := egressdomain.ExtensionScopes()
	egressdomain.SetExtensionScopes([]egressdomain.Scope{scope})
	t.Cleanup(func() { egressdomain.SetExtensionScopes(scopes) })
	cipher, _ := security.NewCipher(base64.StdEncoding.EncodeToString(make([]byte, 32)))
	var mu sync.Mutex
	bootstrapped := false
	added := false
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch {
		case r.URL.Path == "/hatch/session/bootstrap/":
			mu.Lock()
			bootstrapped = true
			mu.Unlock()
			w.WriteHeader(http.StatusBadRequest)
		case r.Method == http.MethodGet && r.URL.Path == "/ac/":
			if !strings.Contains(r.Header.Get("Cookie"), "datr=meta-datr") {
				t.Errorf("meta cookie not reused: %q", r.Header.Get("Cookie"))
			}
			_, _ = io.WriteString(w, `<html>"LSD",[],{"token":"lsd1"};"DTSGInitialData",[],{"token":"dtsg1"};"server_revision":123</html>`)
		case r.Method == http.MethodPost && r.URL.Path == "/ac/api/graphql/":
			form, _ := url.ParseQuery(string(body))
			op := form.Get("fb_api_req_friendly_name")
			switch op {
			case "FXAccountsCenterUnifiedContactPointRootQuery":
				_, _ = io.WriteString(w, `{"data":{"fxcal_settings":{"node":{"all_contact_points":[{"contact_point_type":"EMAIL","normalized_contact_point":"old@example.com","contact_point_status":"CONFIRMED"}]}}}}`)
			case "FXAccountsCenterUnifiedAddContactPointMutation":
				mu.Lock()
				added = true
				mu.Unlock()
				_, _ = io.WriteString(w, `{"data":{"xfb_add_feta_contact_point":{"success":true}}}`)
			default:
				_, _ = io.WriteString(w, `{"data":{}}`)
			}
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	manager := infraegress.NewManager(egressRepositoryStub{}, cipher)
	registrar := NewRegistrar(manager, RegisterConfig{SiteURL: server.URL, BootstrapURL: server.URL + "/hatch/session/bootstrap/", Lang: "zh-CN", Region: "SG"})
	registrar.accountsCenterURL = server.URL + "/ac"
	registrar.cookieHost = "muse.ai"
	plainJar, _ := json.Marshal([]cookie{{Name: "hatch_sess", Value: "sess", Domain: ".muse.ai", Path: "/"}})
	encrypted, _ := cipher.Encrypt(string(plainJar))
	metaJSON, _ := json.Marshal([]cookie{{Name: "datr", Value: "meta-datr", Domain: ".auth.meta.com", Path: "/"}})
	credential := accountdomain.Credential{ID: 11, Provider: accountdomain.ProviderMuse, Email: "old@example.com", EncryptedAccessToken: encrypted}
	reg, err := registrar.NewRebindState(credential, cipher, "", string(metaJSON), "macos-intel", "zh-CN", "SG", 0, "rebind-meta")
	if err != nil {
		t.Fatal(err)
	}
	if err := registrar.StartRebind(context.Background(), reg, "old@example.com", "new@example.com", "SG", nil); err != nil {
		t.Fatalf("StartRebind: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if bootstrapped {
		t.Fatal("bootstrap should be skipped when only Meta cookies are available")
	}
	if !added {
		t.Fatal("add_email was not called")
	}
}
