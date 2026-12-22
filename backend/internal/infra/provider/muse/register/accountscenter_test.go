package register

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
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
			case "useFXSettingsUpdateReviewTimesMutation":
				_, _ = io.WriteString(w, `{"data":{"xfb_meta_security_checkup_update_review_times":{"success":true}}}`)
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
	contacts := []string{
		"FXAccountsCenterAccountOverviewContactPointsRouteResolverQuery",
		"FXAccountsCenterUnifiedContactPointManageDefaultQuery",
		"FXAccountsCenterUnifiedContactPointRootQuery",
	}
	want := append([]string{}, contacts...)
	want = append(want, "useFXSettingsUpdateReviewTimesMutation", "FXAccountsCenterUnifiedAddContactPointQuery", "FXAccountsCenterUnifiedAddContactPointMutation",
		"FXAccountsCenterUnifiedVerifyContactPointQuery", "FXAccountsCenterUnifiedVerifyContactPointMutation")
	want = append(want, contacts...)
	want = append(want, "FXAccountsCenterUnifiedDeleteContactPointMutation")
	want = append(want, contacts...)
	if !slices.Equal(ops, want) {
		t.Fatalf("unexpected protocol order %v", ops)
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
			case "useFXSettingsUpdateReviewTimesMutation":
				_, _ = io.WriteString(w, `{"data":{"xfb_meta_security_checkup_update_review_times":{"success":true}}}`)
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

func TestCenterCookieScopeRotationAndResume(t *testing.T) {
	const center = "https://accountscenter.meta.com/"
	const auth = "https://auth.meta.com/"
	reg := &RegistrationState{Cookies: []cookie{
		{Name: "device", Value: "old", Domain: ".meta.com", Path: "/"},
		{Name: "device", Value: "new", Domain: ".meta.com", Path: "/"},
		{Name: "device", Value: "api", Domain: ".meta.com", Path: "/api"},
		{Name: "expired", Value: "x", Domain: ".meta.com", Expires: 1},
		{Name: "other", Value: "x", Domain: ".other.meta.com"},
		{Name: "__Host-private", Value: "auth", Domain: "auth.meta.com", HostOnly: true},
		{Name: "muse", Value: "x", Domain: ".muse.ai"},
	}}
	_, _, err := navigateForTest(t, reg, center, "accountscenter_html", func(req *http.Request, external bool) *http.Response {
		got := req.Header.Get("Cookie")
		switch req.URL.String() {
		case center:
			if got != "device=new" {
				t.Errorf("initial cookies: %q", got)
			}
			return &http.Response{StatusCode: 302, Header: http.Header{"Location": {auth}}}
		case auth:
			if !strings.Contains(got, "__Host-private=auth") || !strings.Contains(got, "device=new") || req.Header.Get("Sec-Fetch-Site") != "same-site" {
				t.Errorf("auth hop: %q", got)
			}
			return &http.Response{StatusCode: 302, Header: http.Header{"Location": {center + "return"}, "Set-Cookie": {
				"device=updated; Domain=.meta.com; Path=/; Secure",
				"bad=foreign; Domain=accountscenter.meta.com; Path=/",
			}}}
		default:
			if got != "device=updated" {
				t.Errorf("return cookies: %q", got)
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("ok"))}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(reg)
	var resumed RegistrationState
	if err != nil || json.Unmarshal(raw, &resumed) != nil || resumed.ACS == nil {
		t.Fatal("lost session")
	}
	if got := requestCookieHeader(resumed.ACS.Cookies, "accountscenter.meta.com", "/api/graphql/"); got != "device=api" {
		t.Fatal(got)
	}
	if got := requestCookieHeader(resumed.Cookies, "accountscenter.meta.com", "/"); got != "device=new" {
		t.Fatal("modified login jar", got)
	}
}

func TestCenterRejectionNeverRemovesOriginal(t *testing.T) {
	for _, tc := range []struct{ name, reply, want string }{
		{"explicit", `{"success":false,"data":null}`, "accountscenter_rejected"},
		{"business error", `{"error":{"code":"DENIED"},"data":null}`, "accountscenter_rejected"},
		{"partial rejection", `{"data":{"xfb_verify_feta_contact_point":{"success":false}},"hasNext":true}`, "accountscenter_rejected"},
		{"expired", `{"errors":[{"extensions":{"code":"UNAUTHENTICATED"}}]}`, "accountscenter_login_required"},
		{"mixed", `{"data":{"xfb_verify_feta_contact_point":{"success":true}},"errors":[{"message":"Permission denied"}]}`, "accountscenter_rejected"},
		{"nonzero code", `{"data":{"xfb_verify_feta_contact_point":{"success":true,"error_code":42,"error_text":""}}}`, "accountscenter_verify_failed"},
		{"envelope code", `{"error_code":42,"data":{"xfb_verify_feta_contact_point":{"success":true}}}`, "accountscenter_rejected"},
		{"another operation", `{"data":{"xfb_verify_feta_contact_point":{"success":true,"client_mutation_id":"unrelated"}}}`, "accountscenter_receipt_mismatch"},
		{"verify refused", `{"data":{"xfb_verify_feta_contact_point":{"success":false}}}`, "accountscenter_verify_failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := pageTestRegistrar(t, func(w http.ResponseWriter, req *http.Request) {
				switch op := req.FormValue("fb_api_req_friendly_name"); op {
				case "FXAccountsCenterUnifiedVerifyContactPointQuery":
					io.WriteString(w, `{"data":{}}`)
				case "FXAccountsCenterUnifiedVerifyContactPointMutation":
					io.WriteString(w, tc.reply)
				default:
					t.Error("unexpected follow-up after rejection", op)
					w.WriteHeader(400)
				}
			})
			r.accountsCenterURL = r.siteURL
			reg := &RegistrationState{Email: "new@example.org", ACS: &AccountsCenterState{NewEmail: "new@example.org", OldEmail: "old@example.org"}}
			_, err := r.CompleteRebind(t.Context(), reg, "123456", nil)
			if e, ok := err.(*RegistrationError); !ok || e.Code != tc.want {
				t.Fatalf("want %s, got %v", tc.want, err)
			}
		})
	}
}

func TestCenterReadUsesOnlyCompleteSnapshot(t *testing.T) {
	const valid = `{"all_contact_points":[{"contact_point_type":"EMAIL","normalized_contact_point":"new@example.org","contact_point_status":"CONFIRMED"}]}`
	for _, tc := range []struct {
		name, root, manage string
		want               int
	}{
		{"null", `{"contact_point_node":{"all_contact_points":null}}`, valid, 1},
		{"second node", `{"contact_point_node":{"all_contact_points":null},"node":` + valid + `}`, `{}`, 1},
		{"partial", `{"node":{"all_contact_points":[null]}}`, valid, 1},
		{"paged", `{"node":{"all_contact_points":[],"page_info":{"has_next_page":true}}}`, valid, 1},
		{"invalid page marker", `{"node":{"all_contact_points":[],"page_info":{"has_next_page":"true"}}}`, `{}`, -1},
		{"masked", `{"node":{"all_contact_points":[{"contact_point_type":"EMAIL","normalized_contact_point":"s***@example.org","contact_point_status":"CONFIRMED"}]}}`, `{}`, -1},
		{"empty is complete", `{"node":{"all_contact_points":[]}}`, valid, 0},
		{"neither complete", `{"node":{"all_contact_points":[null]}}`, `{"all_contact_points":null}`, -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := pageTestRegistrar(t, func(w http.ResponseWriter, req *http.Request) {
				switch op := req.FormValue("fb_api_req_friendly_name"); op {
				case "FXAccountsCenterAccountOverviewContactPointsRouteResolverQuery":
					io.WriteString(w, `{"data":{}}`)
				case "FXAccountsCenterUnifiedContactPointManageDefaultQuery":
					io.WriteString(w, `{"data":{"fxcal_settings":{"node":`+tc.manage+`}}}`)
				case "FXAccountsCenterUnifiedContactPointRootQuery":
					io.WriteString(w, `{"data":{"fxcal_settings":`+tc.root+`}}`)
				default:
					t.Error("unexpected operation", op)
				}
			})
			r.accountsCenterURL = r.siteURL
			points, err := r.FetchContactPoints(t.Context(), &RegistrationState{ACS: &AccountsCenterState{}})
			if tc.want < 0 {
				if !incompleteResponse(err) || points != nil {
					t.Fatal(points, err)
				}
			} else if err != nil || len(points) != tc.want {
				t.Fatal(points, err)
			}
		})
	}
}

func TestCenterMutationReceipts(t *testing.T) {
	for _, tc := range []struct{ name, op, body, want string }{
		{"review", "useFXSettingsUpdateReviewTimesMutation", `{"data":{"xfb_meta_security_checkup_update_review_times":{"success":true}},"extensions":{"is_final":true}}`, ""},
		{"review error", "useFXSettingsUpdateReviewTimesMutation", `{"data":{"xfb_meta_security_checkup_update_review_times":{"success":true,"error_code":"3"}}}`, "accountscenter_review_failed"},
		{"add", "FXAccountsCenterUnifiedAddContactPointMutation", `{"data":{"xfb_add_feta_contact_point":{"success":true,"add_cp_result":{"success":true,"client_mutation_id":"test"},"auto_conf_result":null,"client_mutation_id":"test","error_text":"","normalized_contact_point":"new@EXAMPLE.org"}},"extensions":{"is_final":true}}`, ""},
		{"nested failure", "FXAccountsCenterUnifiedAddContactPointMutation", `{"data":{"xfb_add_feta_contact_point":{"success":true,"add_cp_result":{"success":false}}}}`, "accountscenter_add_failed"},
		{"foreign address", "FXAccountsCenterUnifiedAddContactPointMutation", `{"data":{"xfb_add_feta_contact_point":{"success":true,"normalized_contact_point":"different@example.org"}}}`, "accountscenter_receipt_mismatch"},
		{"verify", "FXAccountsCenterUnifiedVerifyContactPointMutation", `{"data":{"xfb_verify_feta_contact_point":{"client_mutation_id":"test","success":true,"error_code":0,"error_text":"","verified_contact_point_nonce":null}},"extensions":{"is_final":true}}`, ""},
		{"delete", "FXAccountsCenterUnifiedDeleteContactPointMutation", `{"data":{"xfb_delete_feta_contact_point":{"client_mutation_id":"test","success":true,"error_code":0,"error_text":""}},"extensions":{"is_final":true}}`, ""},
		{"not final", "FXAccountsCenterUnifiedDeleteContactPointMutation", `{"data":{"xfb_delete_feta_contact_point":{"client_mutation_id":"test","success":true}},"extensions":{"is_final":false}}`, "accountscenter_incomplete"},
		{"explicit error in partial", "FXAccountsCenterUnifiedDeleteContactPointMutation", `{"data":{"xfb_delete_feta_contact_point":{"client_mutation_id":"test","success":true,"error_code":42}},"hasNext":true}`, "accountscenter_rejected"},
		{"denied route", "FXAccountsCenterAccountOverviewContactPointsRouteResolverQuery", `{"data":{"fx_accounts_center_route_requirement":{"can_user_access_unified_contact_point_settings":false}}}`, "accountscenter_rejected"},
		{"ineligible", "FXAccountsCenterUnifiedContactPointRootQuery", `{"data":{"xfb_is_feta_account_eligible_for_flow":false,"fxcal_settings":{"node":{"all_contact_points":[]}}}}`, "accountscenter_rejected"},
		{"denied despite partial list", "FXAccountsCenterUnifiedContactPointManageDefaultQuery", `{"data":{"fxcal_settings":{"node":{"success":false}}},"hasNext":true}`, "accountscenter_rejected"},
		{"add form error", "FXAccountsCenterUnifiedAddContactPointQuery", `{"data":{"fxcal_settings":{"node":{"error_code":4}}}}`, "accountscenter_rejected"},
		{"verify form error", "FXAccountsCenterUnifiedVerifyContactPointQuery", `{"data":{"fxcal_settings":{"node":{"success":false}}}}`, "accountscenter_rejected"},
		{"no contact list", "FXAccountsCenterUnifiedContactPointRootQuery", `{"data":{"fxcal_settings":{"node":{"all_contact_points":null}}}}`, "accountscenter_list_incomplete"},
		{"node rejection", "FXAccountsCenterUnifiedContactPointRootQuery", `{"data":{"fxcal_settings":{"node":{"success":false,"all_contact_points":[]}}}}`, "accountscenter_rejected"},
		{"expired", "FXAccountsCenterUnifiedContactPointRootQuery", `{"error":{"code":"LOGIN_REQUIRED"}}`, "accountscenter_login_required"},
		{"login with metadata", "FXAccountsCenterUnifiedContactPointRootQuery", `{"redirect":"/","extensions":{"is_final":true}}`, "accountscenter_login_required"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := pageTestRegistrar(t, func(w http.ResponseWriter, req *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, "\ufefffor (;;);"+tc.body)
			})
			r.accountsCenterURL = r.siteURL
			_, err := r.accountsCenterGraphQL(t.Context(), &RegistrationState{ACS: &AccountsCenterState{}}, tc.op, "fixture", map[string]any{"client_mutation_id": "test", "contact_point": "new@example.org"}, "")
			if tc.want == "" {
				if err != nil {
					t.Fatal(err)
				}
				return
			}
			failure, ok := err.(*RegistrationError)
			if !ok || failure.Code != tc.want || failure.Upstream == nil || failure.Upstream.Status != 200 || failure.Upstream.Body == "" || !strings.Contains(failure.Upstream.Source, tc.op) {
				t.Fatal("wrong response decision", tc.want, err)
			}
		})
	}
}

func TestContactTypeAndStatusHaveOneNormalization(t *testing.T) {
	list := []any{map[string]any{"contact_point_type": " email ", "normalized_contact_point": " OLD@example.org ", "contact_point_status": " Confirmed "}}
	points := completeContactList(list)
	if len(points) != 1 || !contactMatches(points, "old@example.org", true) || !contactMatches(points, "old@example.org", false) {
		t.Fatal("a present email must not be counted as removed")
	}
}
