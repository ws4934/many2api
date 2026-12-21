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
	"testing"

	egressdomain "github.com/chenyme/grok2api/backend/internal/domain/egress"
	infraegress "github.com/chenyme/grok2api/backend/internal/infra/egress"
	"github.com/chenyme/grok2api/backend/internal/infra/security"
)

func TestTelemetryDisabledByDefault(t *testing.T) {
	scopes := egressdomain.ExtensionScopes()
	egressdomain.SetExtensionScopes([]egressdomain.Scope{scope})
	t.Cleanup(func() { egressdomain.SetExtensionScopes(scopes) })
	cipher, _ := security.NewCipher(base64.StdEncoding.EncodeToString(make([]byte, 32)))
	manager := infraegress.NewManager(egressRepositoryStub{}, cipher)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("telemetry should be disabled, got %s", r.URL.Path)
	}))
	defer server.Close()
	registrar := NewRegistrar(manager, RegisterConfig{SiteURL: server.URL, Lang: "zh-CN", Region: "SG"})
	registrar.cookieHost = "muse.ai"
	reg := registrar.NewRegistration("s", "", "zh-CN", "SG", TaskProxy{})
	reg.WaterfallID = "wf1"
	logs := []string{}
	logFn := func(s string) { logs = append(logs, s) }
	registrar.caaPageShown(context.Background(), reg, logFn)
	registrar.sendRegistrationTelemetry(context.Background(), reg, logFn)
	if len(logs) != 0 {
		t.Fatalf("unexpected logs: %v", logs)
	}
}

func TestTelemetryEnabledSendsCAAAndFalco(t *testing.T) {
	scopes := egressdomain.ExtensionScopes()
	egressdomain.SetExtensionScopes([]egressdomain.Scope{scope})
	t.Cleanup(func() { egressdomain.SetExtensionScopes(scopes) })
	cipher, _ := security.NewCipher(base64.StdEncoding.EncodeToString(make([]byte, 32)))
	manager := infraegress.NewManager(egressRepositoryStub{}, cipher)
	var mu sync.Mutex
	var caaBody, falcoBody map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/api/auth/caa-events":
			if r.Method != http.MethodPost || r.Header.Get("Origin") != "" {
				t.Errorf("caa headers invalid: %v", r.Header)
			}
			mu.Lock()
			_ = json.Unmarshal(body, &caaBody)
			mu.Unlock()
			w.WriteHeader(http.StatusAccepted)
			_, _ = io.WriteString(w, `{"accepted":1}`)
		case "/api/falco":
			if r.Method != http.MethodPost {
				t.Errorf("falco method = %s", r.Method)
			}
			mu.Lock()
			_ = json.Unmarshal(body, &falcoBody)
			mu.Unlock()
			_, _ = io.WriteString(w, `{"success":true,"accepted":2}`)
		default:
			t.Errorf("unexpected %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	registrar := NewRegistrar(manager, RegisterConfig{SiteURL: server.URL, Lang: "zh-CN", Region: "SG", CaaEnabled: true, FalcoEnabled: true})
	registrar.cookieHost = "muse.ai"
	reg := registrar.NewRegistration("s", "", "zh-CN", "SG", TaskProxy{})
	reg.WaterfallID = "wf1"
	reg.FalcoUser = map[string]any{"kind": "user", "identifier": "123", "claims": []string{"at.test"}}
	var logs []string
	logFn := func(s string) { logs = append(logs, s) }
	registrar.caaPageShown(context.Background(), reg, logFn)
	registrar.sendRegistrationTelemetry(context.Background(), reg, logFn)
	mu.Lock()
	defer mu.Unlock()
	events, _ := caaBody["events"].([]any)
	if len(events) != 1 {
		t.Fatalf("caa body = %#v", caaBody)
	}
	ev, _ := events[0].(map[string]any)
	if ev["event_name"] != "contactpoint_page_shown" || ev["waterfall_id"] != "wf1" {
		t.Fatalf("caa event = %#v", ev)
	}
	falcoEvents, _ := falcoBody["events"].([]any)
	if len(falcoEvents) != 2 || falcoBody["machineId"] != "not_set" {
		t.Fatalf("falco body = %#v", falcoBody)
	}
	user, _ := falcoBody["user"].(map[string]any)
	if user["kind"] != "user" || user["identifier"] != "123" {
		t.Fatalf("falco user = %#v", user)
	}
	for _, raw := range falcoEvents {
		m, _ := raw.(map[string]any)
		if m["event"] == "hatch_web_interaction" {
			payload, _ := m["payload"].(string)
			if !strings.Contains(payload, `"device_locale":"zh-CN"`) || !strings.Contains(payload, `"trace_policy_referrer"`) {
				t.Fatalf("falco interaction payload = %s", payload)
			}
		}
	}
}

func TestParseFalcoUserFromRSC(t *testing.T) {
	html := `{\"prelude\":{\"user\":{\"kind\":\"user\",\"identifier\":\"1430936510113228\",\"claims\":[\"at.ABC\"]}}}`
	user := parseFalcoUser(html)
	if user == nil || user["identifier"] != "1430936510113228" || len(asList(user["claims"])) != 1 {
		t.Fatalf("user = %#v", user)
	}
}
