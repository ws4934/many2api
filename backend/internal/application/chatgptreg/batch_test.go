package chatgptreg

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	settingsdomain "github.com/chenyme/grok2api/backend/internal/domain/settings"
	chatgptregister "github.com/chenyme/grok2api/backend/internal/infra/provider/chatgpt/register"
	"github.com/chenyme/grok2api/backend/internal/repository"
)

func TestStartBatchSchedulesBoundedTasks(t *testing.T) {
	svc := NewService(chatgptregister.NewRegistrar(), nil, nil, nil, nil, Config{EmailProvider: "omnimail", MaxConcurrent: 2})
	view, err := svc.StartBatch(context.Background(), 0, StartInput{EmailProvider: "omnimail", Count: 5}, false)
	if err != nil {
		t.Fatalf("StartBatch: %v", err)
	}
	if view.Total != 5 {
		t.Fatalf("total = %d, want 5", view.Total)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		current, err := svc.GetBatch(view.ID)
		if err != nil {
			t.Fatalf("GetBatch: %v", err)
		}
		if current.State == "done" {
			if current.Failed != 5 || current.Succeeded != 0 || current.Pending != 0 {
				t.Fatalf("unexpected batch result: %+v", current)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("batch did not finish: %+v", current)
		}
		time.Sleep(20 * time.Millisecond)
	}
	svc.mu.Lock()
	active := svc.active
	svc.mu.Unlock()
	if active != 0 {
		t.Fatalf("active = %d, want 0", active)
	}
}

func TestAutoReplenishSettingsValidation(t *testing.T) {
	svc := NewService(chatgptregister.NewRegistrar(), nil, nil, nil, nil, Config{EmailProvider: "omnimail"})
	if _, err := svc.UpdateAutoReplenish(context.Background(), AutoReplenishSettings{Enabled: true, TargetAvailable: 10, BatchSize: 2, IntervalSeconds: 60, EmailProvider: "manual"}); err == nil {
		t.Fatal("expected manual provider to be rejected for auto replenish")
	}
	status, err := svc.UpdateAutoReplenish(context.Background(), AutoReplenishSettings{Enabled: true, TargetAvailable: 10, BatchSize: 2, IntervalSeconds: 60, EmailProvider: "icloud"})
	if err != nil {
		t.Fatalf("UpdateAutoReplenish: %v", err)
	}
	if !status.Settings.Enabled || status.Settings.EmailProvider != "icloud" || status.Settings.BatchSize != 2 {
		t.Fatalf("unexpected status: %+v", status)
	}
}

type chatgptSettingsRepoStub struct {
	value settingsdomain.ChatGPTRegistrationSettings
	found bool
}

func (r *chatgptSettingsRepoStub) Get(context.Context) (settingsdomain.ChatGPTRegistrationSettings, bool, error) {
	return r.value, r.found, nil
}

func (r *chatgptSettingsRepoStub) Save(_ context.Context, value settingsdomain.ChatGPTRegistrationSettings) error {
	r.value, r.found = value, true
	return nil
}

func TestAutoReplenishSettingsPersistAndReload(t *testing.T) {
	repo := &chatgptSettingsRepoStub{}
	cfg := Config{EmailProvider: "omnimail"}
	svc := NewService(chatgptregister.NewRegistrar(), nil, nil, nil, nil, cfg)
	if err := svc.AttachSettingsRepository(context.Background(), repo); err != nil {
		t.Fatalf("attach: %v", err)
	}
	want := AutoReplenishSettings{Enabled: true, TargetAvailable: 8, BatchSize: 2, IntervalSeconds: 90, EmailProvider: "icloud", LoginExisting: true}
	if _, err := svc.UpdateAutoReplenish(context.Background(), want); err != nil {
		t.Fatalf("update: %v", err)
	}
	reloaded := NewService(chatgptregister.NewRegistrar(), nil, nil, nil, nil, cfg)
	if err := reloaded.AttachSettingsRepository(context.Background(), repo); err != nil {
		t.Fatalf("reload attach: %v", err)
	}
	status, err := reloaded.AutoReplenishState(context.Background())
	if err != nil {
		t.Fatalf("state: %v", err)
	}
	if status.Settings.Enabled != want.Enabled || status.Settings.TargetAvailable != want.TargetAvailable || status.Settings.BatchSize != want.BatchSize || status.Settings.IntervalSeconds != want.IntervalSeconds || status.Settings.EmailProvider != want.EmailProvider || !status.Settings.LoginExisting {
		t.Fatalf("reloaded settings = %+v", status.Settings)
	}
}

func TestSessionViewLogsIsEmptyArrayNotNull(t *testing.T) {
	sess := &session{id: "test", state: "starting", step: "准备任务"}
	view := sess.view()
	if view.Logs == nil || len(view.Logs) != 0 {
		t.Fatalf("logs = %#v, want non-nil empty slice", view.Logs)
	}
}

type chatgptTaskStoreStub struct {
	records map[string]repository.ChatGPTTaskRecord
}

func (r *chatgptTaskStoreStub) Upsert(_ context.Context, record repository.ChatGPTTaskRecord) error {
	if r.records == nil {
		r.records = map[string]repository.ChatGPTTaskRecord{}
	}
	r.records[record.ID] = record
	return nil
}

func (r *chatgptTaskStoreStub) List(context.Context, int) ([]repository.ChatGPTTaskRecord, error) {
	out := make([]repository.ChatGPTTaskRecord, 0, len(r.records))
	for _, record := range r.records {
		out = append(out, record)
	}
	return out, nil
}

func (r *chatgptTaskStoreStub) Get(_ context.Context, id string) (repository.ChatGPTTaskRecord, bool, error) {
	record, ok := r.records[id]
	return record, ok, nil
}

func (r *chatgptTaskStoreStub) DeleteFinished(context.Context) (int64, error) {
	var deleted int64
	for id, record := range r.records {
		if record.State == "done" || record.State == "failed" || record.State == "cancelled" {
			delete(r.records, id)
			deleted++
		}
	}
	return deleted, nil
}

func TestTaskStoreRestoresInterruptedAndClearsFinished(t *testing.T) {
	now := time.Now().UTC()
	store := &chatgptTaskStoreStub{records: map[string]repository.ChatGPTTaskRecord{
		"done":    {ID: "done", State: "done", Step: "注册完成", Logs: []string{"ok"}, CreatedAt: now, UpdatedAt: now},
		"running": {ID: "running", State: "running", Step: "检测代理", Logs: []string{"proxy"}, CreatedAt: now, UpdatedAt: now},
	}}
	svc := NewService(chatgptregister.NewRegistrar(), nil, nil, nil, nil, Config{})
	if err := svc.AttachTaskStore(context.Background(), store); err != nil {
		t.Fatalf("attach: %v", err)
	}
	view, err := svc.Get("running")
	if err != nil || view.State != "failed" || !strings.Contains(view.Error, "服务重启") {
		t.Fatalf("interrupted view = %+v err=%v", view, err)
	}
	deleted, err := svc.ClearFinished(context.Background())
	if err != nil || deleted != 2 {
		t.Fatalf("clear deleted=%d err=%v", deleted, err)
	}
	if _, err := svc.Get("done"); err == nil {
		t.Fatal("cleared task still available")
	}
}

func TestImageQuotaAccountNeed(t *testing.T) {
	cases := []struct {
		name       string
		deficit    int64
		perAccount int
		maxBatch   int
		want       int
	}{
		{"zero deficit", 0, 2, 5, 0},
		{"round up", 3, 2, 5, 2},
		{"exact", 4, 2, 5, 2},
		{"cap batch", 20, 2, 5, 5},
		{"default per account", 3, 0, 5, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := imageQuotaAccountNeed(tc.deficit, tc.perAccount, tc.maxBatch); got != tc.want {
				t.Fatalf("imageQuotaAccountNeed(%d,%d,%d) = %d, want %d", tc.deficit, tc.perAccount, tc.maxBatch, got, tc.want)
			}
		})
	}
}

func TestNormalizeAutoReplenishImageQuotaBasis(t *testing.T) {
	settings := normalizeAutoReplenish(AutoReplenishSettings{Enabled: true, Basis: "IMAGE_QUOTA", TargetImageQuota: 9, ImageQuotaPerAccount: 3}, Config{})
	if settings.Basis != "image_quota" || settings.TargetImageQuota != 9 || settings.ImageQuotaPerAccount != 3 {
		t.Fatalf("normalized settings = %+v", settings)
	}
	legacy := normalizeAutoReplenish(AutoReplenishSettings{Enabled: true, TargetAvailable: 5}, Config{})
	if legacy.Basis != "accounts" || legacy.TargetImageQuota != 10 || legacy.ImageQuotaPerAccount != 2 {
		t.Fatalf("legacy normalized settings = %+v", legacy)
	}
}

func TestOmniMailKeyWithoutLoginEmail(t *testing.T) {
	cfg := Config{OmniMailBaseURL: "https://mail.example.org", OmniMailPassword: "om_sk_fixture", ICloudForward: "f@example.org"}
	svc := NewService(nil, nil, nil, nil, nil, cfg)
	options := svc.Options()
	if options["defaultEmailProvider"] != "omnimail" || options["omniMailConfigured"] != true || options["iCloudConfigured"] != true ||
		svc.defaultReloginEmailProvider("a@icloud.com") != "icloud" || svc.defaultReloginEmailProvider("a@example.org") != "omnimail" {
		t.Fatal("key-only config not recognized")
	}
	cfg.OmniMailPassword = "password"
	svc = NewService(nil, nil, nil, nil, nil, cfg)
	options = svc.Options()
	if options["defaultEmailProvider"] != "manual" || options["omniMailConfigured"] != false || options["iCloudConfigured"] != false ||
		svc.defaultReloginEmailProvider("a@example.org") != "manual" {
		t.Fatal("accepted password without login email")
	}
}

func TestDefaultReloginEmailProvider(t *testing.T) {
	manual := NewService(nil, nil, nil, nil, nil, Config{})
	if got := manual.defaultReloginEmailProvider("a@example.com"); got != "manual" {
		t.Fatalf("without OmniMail provider = %q, want manual", got)
	}
	omni := NewService(nil, nil, nil, nil, nil, Config{OmniMailBaseURL: "http://omni", OmniMailEmail: "a@b.c", OmniMailPassword: "secret"})
	if got := omni.defaultReloginEmailProvider("a@example.com"); got != "omnimail" {
		t.Fatalf("domain provider = %q, want omnimail", got)
	}
	if got := omni.defaultReloginEmailProvider("a@icloud.com"); got != "manual" {
		t.Fatalf("iCloud without forward = %q, want manual", got)
	}
	if got := omni.defaultReloginEmailProvider("someone@gmail.com"); got != "manual" {
		t.Fatalf("public mail domain = %q, want manual", got)
	}
	if got := omni.defaultReloginEmailProvider("user@custom-domain.test"); got != "omnimail" {
		t.Fatalf("custom domain = %q, want omnimail", got)
	}
	icloud := NewService(nil, nil, nil, nil, nil, Config{OmniMailBaseURL: "http://omni", OmniMailEmail: "a@b.c", OmniMailPassword: "secret", ICloudForward: "forward@example.com"})
	if got := icloud.defaultReloginEmailProvider("a@icloud.com"); got != "icloud" {
		t.Fatalf("iCloud provider = %q, want icloud", got)
	}
}

func TestStartReloginValidatesInput(t *testing.T) {
	svc := NewService(nil, nil, nil, nil, nil, Config{})
	if _, err := svc.StartRelogin(context.Background(), 1, ReloginInput{}); err == nil {
		t.Fatal("expected missing account id error")
	}
	if _, err := svc.StartRelogin(context.Background(), 1, ReloginInput{AccountID: 7}); err == nil || !strings.Contains(err.Error(), "账号服务不可用") {
		t.Fatalf("expected account service error, got %v", err)
	}
}

func TestBuildSeedPrefersPlatformOAuth(t *testing.T) {
	svc := NewService(chatgptregister.NewRegistrar(), nil, nil, nil, nil, Config{})
	now := time.Now().UTC()
	result := chatgptregister.Result{
		Email: "a@example.com", UserID: "user-1", TeamID: "ws-1", Plan: "plus",
		AccessToken: "web-AT", ExpiresAt: now.Add(time.Hour),
		Cookies:        []*http.Cookie{{Name: "__Secure-next-auth.session-token", Value: "cookie"}},
		BrowserProfile: `{"name":"registration-macos-chrome146"}`, ClientVersion: "prod-registration", ClientBuild: "1234567", SessionID: "session-registration",
		PlatformOAuth: &chatgptregister.PlatformOAuth{AccessToken: "oauth-AT", RefreshToken: "oauth-RT", IDToken: "oauth-ID", ExpiresAt: now.Add(2 * time.Hour)},
	}
	seed, err := svc.buildSeed(result, "device-1")
	if err != nil {
		t.Fatalf("buildSeed Platform OAuth: %v", err)
	}
	if seed.AccessToken != "oauth-AT" || seed.RefreshToken != "oauth-RT" || seed.State["client_profile"] != "platform_pkce_v1" || seed.State["auth_kind"] != "" || seed.State["id_token"] != "oauth-ID" || seed.State["device_id"] != "device-1" {
		t.Fatalf("seed = %+v state=%v", seed, seed.State)
	}
	if seed.State["browser_profile"] == "" || seed.State["client_version"] != "prod-registration" || seed.State["client_build_number"] != "1234567" || seed.State["session_id"] != "session-registration" {
		t.Fatalf("registration browser/client state missing: %v", seed.State)
	}
	if !seed.ExpiresAt.Equal(now.Add(2 * time.Hour)) {
		t.Fatalf("expiresAt = %v", seed.ExpiresAt)
	}
	result.PlatformOAuth = nil
	seed, err = svc.buildSeed(result, "device-1")
	if err != nil {
		t.Fatalf("buildSeed fallback: %v", err)
	}
	if seed.State["auth_kind"] != "web_session" || seed.AccessToken != "web-AT" || seed.RefreshToken == "oauth-RT" {
		t.Fatalf("fallback seed = %+v state=%v", seed, seed.State)
	}
	if seed.State["browser_profile"] == "" || seed.State["client_version"] != "prod-registration" {
		t.Fatalf("fallback registration state missing: %v", seed.State)
	}
}
