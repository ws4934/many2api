package settings

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	settingsapp "github.com/chenyme/grok2api/backend/internal/application/settings"
	"github.com/chenyme/grok2api/backend/internal/infra/config"
	"github.com/gin-gonic/gin"
)

func TestMuseRuntimeOnlyReturnsActiveConnection(t *testing.T) {
	for _, tc := range []struct {
		browser bool
		want    string
	}{
		{false, `{"mode":"protocol"}`},
		{true, `{"mode":"browser","maxPages":4}`},
	} {
		var cfg config.Config
		cfg.Provider.Muse = config.MuseProviderConfig{UseBrowser: tc.browser, BrowserURL: "http://internal:9222", MaxPages: 4}
		service := settingsapp.NewService(cfg, time.Time{}, 1, nil, nil, nil)
		router := gin.New()
		NewHandler(service).Register(router.Group("/admin"))
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/admin/settings/muse/runtime", nil))
		if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "private, no-store" || w.Body.String() != `{"data":`+tc.want+`}` {
			t.Fatalf("unexpected runtime: %d %s", w.Code, w.Body.String())
		}
		data, err := json.Marshal(newSettingsResponse(service.Get()).MuseRuntime)
		if err != nil || string(data) != tc.want {
			t.Fatalf("settings snapshot: %s (%v)", data, err)
		}
	}
}

func TestSettingsDTOExcludesBrowserIdentityFields(t *testing.T) {
	data, err := json.Marshal(settingsConfigDTO{})
	if err != nil {
		t.Fatal(err)
	}
	lower := strings.ToLower(string(data))
	for _, forbidden := range []string{"grok_device_id", "x-anonuserid", "x-userid", "x-challenge", "x-signature", "statsig", "castle"} {
		if strings.Contains(lower, forbidden) {
			t.Fatalf("settings response contains forbidden field %q", forbidden)
		}
	}
}

func TestProviderWebSettingsRoundTripWithoutSigningService(t *testing.T) {
	var dto settingsConfigDTO
	body := `{"providerWeb":{"baseURL":"https://grok.com","clearanceMode":"manual","quotaTimeout":"25s","chatTimeout":"2m","streamIdleTimeout":"90s","imageTimeout":"3m","videoTimeout":"10m","mediaConcurrency":4,"freeVideoDurationCap":6,"allowNSFW":true}}`
	if err := json.Unmarshal([]byte(body), &dto); err != nil {
		t.Fatal(err)
	}
	input := dto.toApplication()
	response := newSettingsResponse(settingsapp.Snapshot{Config: input})
	if response.Config.ProviderWeb != dto.ProviderWeb {
		t.Fatalf("Web settings did not round-trip: %#v", response.Config.ProviderWeb)
	}
	data, err := json.Marshal(response.Config.ProviderWeb)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"statsig", "castle", "browser"} {
		if strings.Contains(strings.ToLower(string(data)), forbidden) {
			t.Fatalf("Web settings contain obsolete dependency %q: %s", forbidden, data)
		}
	}
}

func TestSettingsResponseIncludesBuildTokenAuth(t *testing.T) {
	response := newSettingsResponse(settingsapp.Snapshot{Config: settingsapp.EditableConfig{ProviderBuild: settingsapp.ProviderBuildConfig{TokenAuth: "xai-grok-cli"}}})
	data, err := json.Marshal(response)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"tokenAuth":"xai-grok-cli"`) || !strings.Contains(string(data), `"tokenAuthConfigured":true`) {
		t.Fatalf("settings response lost Build token auth: %s", data)
	}
}

func TestSettingsResponseIncludesRecommendedBuildBaseline(t *testing.T) {
	response := newSettingsResponse(settingsapp.Snapshot{RecommendedProviderBuild: settingsapp.ProviderBuildRecommendation{
		ClientVersion: "2.0.15", UserAgent: "Cursor-CLI/unknown",
	}})
	if response.RecommendedProviderBuild.ClientVersion != "2.0.15" || response.RecommendedProviderBuild.UserAgent != "Cursor-CLI/unknown" {
		t.Fatalf("recommended build = %#v", response.RecommendedProviderBuild)
	}
}

func TestSettingsResponseIncludesPreferFreeBuild(t *testing.T) {
	response := newSettingsResponse(settingsapp.Snapshot{Config: settingsapp.EditableConfig{
		Routing: settingsapp.RoutingConfig{PreferFreeBuild: true},
	}})
	if !response.Config.Routing.PreferFreeBuild {
		t.Fatal("preferFreeBuild was lost from settings response")
	}
}

func TestSettingsResponseIncludesMarkBuildChatDeniedAsReauth(t *testing.T) {
	response := newSettingsResponse(settingsapp.Snapshot{Config: settingsapp.EditableConfig{
		Routing: settingsapp.RoutingConfig{MarkBuildChatDeniedAsReauth: true},
	}})
	if !response.Config.Routing.MarkBuildChatDeniedAsReauth {
		t.Fatal("markBuildChatDeniedAsReauth was lost from settings response")
	}
}

func TestSettingsResponseIncludesBuildForbiddenCodes(t *testing.T) {
	response := newSettingsResponse(settingsapp.Snapshot{Config: settingsapp.EditableConfig{
		Accounts: settingsapp.AccountsConfig{
			MarkBuildForbiddenReauth:  true,
			BuildForbiddenReauthCodes: []string{"permission-denied", "team-access-denied"},
		},
	}})
	codes := response.Config.Accounts.BuildForbiddenReauthCodes
	if len(codes) != 2 || codes[0] != "permission-denied" || codes[1] != "team-access-denied" {
		t.Fatalf("Build forbidden codes = %#v", codes)
	}
}

func TestSettingsResponseIncludesSegmentedSelector(t *testing.T) {
	response := newSettingsResponse(settingsapp.Snapshot{Config: settingsapp.EditableConfig{
		Routing: settingsapp.RoutingConfig{SegmentedSelector: settingsapp.SegmentedSelectorConfig{
			Enabled: true, MinCandidates: 3000, WindowSize: 64,
		}},
	}})
	selector := response.Config.Routing.SegmentedSelector
	if !selector.Enabled || selector.MinCandidates != 3000 || selector.WindowSize != 64 {
		t.Fatalf("segmented selector = %#v", selector)
	}
}

func TestProviderAdobeSettingsWireShape(t *testing.T) {
	var dto settingsConfigDTO
	body := `{"providerAdobe":{"sherlockMintAPI":"http://mint:8777","timeout":"1m"}}`
	if err := json.Unmarshal([]byte(body), &dto); err != nil {
		t.Fatal(err)
	}
	want := settingsapp.ProviderAdobeConfig{SherlockMintAPI: "http://mint:8777", Timeout: "1m"}
	if input := dto.toApplication(); input.ProviderAdobe != want {
		t.Fatalf("providerAdobe input = %#v", input.ProviderAdobe)
	}
	data, err := json.Marshal(newSettingsResponse(settingsapp.Snapshot{Config: settingsapp.EditableConfig{ProviderAdobe: want}}))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), body[1:len(body)-1]) {
		t.Fatalf("settings response providerAdobe = %s", data)
	}
}

func TestProviderMuseSettingsWireShape(t *testing.T) {
	var dto settingsConfigDTO
	body := `{"providerMuse":{"useBrowser":true,"browserURL":"http://muse-browser:9222","maxPages":3}}`
	if err := json.Unmarshal([]byte(body), &dto); err != nil {
		t.Fatal(err)
	}
	want := settingsapp.ProviderMuseConfig{UseBrowser: true, BrowserURL: "http://muse-browser:9222", MaxPages: 3}
	if input := dto.toApplication(); input.ProviderMuse != want {
		t.Fatalf("providerMuse input = %#v", input.ProviderMuse)
	}
	data, err := json.Marshal(newSettingsResponse(settingsapp.Snapshot{Config: settingsapp.EditableConfig{ProviderMuse: want}}))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"providerMuse":{"useBrowser":true,"browserURL":"http://muse-browser:9222","maxPages":3,"registration":`) {
		t.Fatalf("settings response providerMuse = %s", data)
	}
}

func TestProviderChatGPTSettingsWireShape(t *testing.T) {
	var dto settingsConfigDTO
	body := `{"providerChatGPT":{"imageConversationModel":"gpt-5","outputTokenLimit":4096,"visionTokens":0,"defaultImageModel":"gpt-image-2","cloudflareClearance":true}}`
	if err := json.Unmarshal([]byte(body), &dto); err != nil {
		t.Fatal(err)
	}
	input := dto.toApplication()
	want := settingsapp.ProviderChatGPTConfig{ImageConversationModel: "gpt-5", OutputTokenLimit: 4096, DefaultImageModel: "gpt-image-2", CloudflareClearance: true}
	if input.ProviderChatGPT != want {
		t.Fatalf("providerChatGPT input = %#v", input.ProviderChatGPT)
	}
	data, err := json.Marshal(newSettingsResponse(settingsapp.Snapshot{Config: settingsapp.EditableConfig{ProviderChatGPT: want}}))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), body[1:len(body)-1]) {
		t.Fatalf("settings response providerChatGPT = %s", data)
	}
}

func TestImageWaitRoundTrip(t *testing.T) {
	var dto settingsConfigDTO
	if err := json.Unmarshal([]byte(`{"routing":{"capacityWait":"500ms","imageCapacityWait":"40s"}}`), &dto); err != nil {
		t.Fatal(err)
	}
	got := newSettingsResponse(settingsapp.Snapshot{Config: dto.toApplication()}).Config.Routing
	if got.CapacityWait != "500ms" || got.ImageCapacityWait != "40s" {
		t.Fatalf("wait settings: %+v", got)
	}
}

func TestMuseBindingsExposeOnlyServiceMetadata(t *testing.T) {
	var cfg config.Config
	reg := &cfg.Provider.Muse.Registration
	reg.OmniMailEmail, reg.OmniMailPassword = "demo@example.test", "synthetic-password"
	reg.GmailOAuthClientID, reg.GmailOAuthClientSecret = "sample", "synthetic-secret"
	reg.InviteCodes = []string{"synthetic-invite"}
	router := gin.New()
	NewHandler(settingsapp.NewService(cfg, time.Time{}, 42, nil, nil, nil)).Register(router.Group("/admin"))
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/admin/settings/muse/credentials", nil))
	var out struct{ Data map[string]any }
	if w.Code != http.StatusOK || w.Header().Get("Cache-Control") != "private, no-store" ||
		json.Unmarshal(w.Body.Bytes(), &out) != nil || len(out.Data) != 7 || out.Data["revision"] != "42" ||
		out.Data["omnimailPasswordConfigured"] != true || out.Data["gmailOAuthClientSecretConfigured"] != true ||
		strings.Contains(w.Body.String(), "synthetic-") {
		t.Fatal("expected a private, redacted service-only response")
	}
}

func TestMuseCredentialWriteRequiresBindingAndRevision(t *testing.T) {
	service := settingsapp.NewService(config.Config{}, time.Time{}, 3, nil, nil, nil)
	router := gin.New()
	NewHandler(service).Register(router.Group("/admin"))
	for _, tc := range []struct {
		body   string
		status int
	}{
		{`{"identity":"","endpoint":"","clearSecret":true}`, http.StatusBadRequest},
		{`{"revision":"3","secret":"synthetic-marker"}`, http.StatusBadRequest},
		{`{"revision":"2","identity":"","endpoint":"","secret":"synthetic-marker"}`, http.StatusConflict},
	} {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodPut, "/admin/settings/muse/credentials/omnimail", strings.NewReader(tc.body)))
		if w.Code != tc.status || w.Header().Get("Cache-Control") != "private, no-store" || strings.Contains(w.Body.String(), "synthetic-marker") {
			t.Fatalf("unexpected response: %d %s", w.Code, w.Body.String())
		}
	}
}

func TestMusePasswordNeverReturned(t *testing.T) {
	var dto settingsConfigDTO
	if err := json.Unmarshal([]byte(`{"providerMuse":{"registration":{"omnimailPassword":"synthetic-marker","omnimailPasswordConfigured":true,"gmailOAuthClientSecret":"gmail-marker","gmailOAuthClientSecretConfigured":true}}}`), &dto); err != nil {
		t.Fatal(err)
	}
	input := dto.toApplication()
	if reg := input.ProviderMuse.Registration; reg.OmniMailPassword != "synthetic-marker" || reg.OmniMailPasswordConfigured ||
		reg.GmailOAuthClientSecret != "gmail-marker" || reg.GmailOAuthClientSecretConfigured {
		t.Fatal("lost password or trusted a client-supplied configured flag")
	}
	out, err := json.Marshal(newSettingsResponse(settingsapp.Snapshot{Config: input}))
	if err != nil || strings.Contains(string(out), "-marker") || strings.Contains(string(out), `"omnimailPassword":`) ||
		strings.Contains(string(out), `"gmailOAuthClientSecret":`) || !strings.Contains(string(out), `"omnimailPasswordConfigured":true`) ||
		!strings.Contains(string(out), `"gmailOAuthClientSecretConfigured":true`) {
		t.Fatal("credentials must be write-only", err)
	}
}
