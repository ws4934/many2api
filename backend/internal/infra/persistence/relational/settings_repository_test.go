package relational

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	settingsdomain "github.com/chenyme/grok2api/backend/internal/domain/settings"
	repositorypkg "github.com/chenyme/grok2api/backend/internal/repository"
)

func TestRuntimeSettingsRepositoryRoundTrip(t *testing.T) {
	ctx := context.Background()
	database, err := OpenSQLite(ctx, filepath.Join(t.TempDir(), "settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if err := database.InitializeSchema(ctx); err != nil {
		t.Fatal(err)
	}
	repository := NewRuntimeSettingsRepository(database)
	if _, _, _, found, err := repository.Get(ctx); err != nil || found {
		t.Fatalf("initial get found = %v, err = %v", found, err)
	}
	settings := settingsdomain.Config{
		Server:      settingsdomain.ServerConfig{MaxConcurrentRequests: 2048},
		ProviderWeb: settingsdomain.ProviderWebConfig{BaseURL: "https://grok.com", ChatTimeout: time.Minute},
		Media: settingsdomain.MediaConfig{
			MaxImageBytes: 16 << 20, MaxTotalBytes: 1 << 30, CleanupThresholdPercent: 80,
			CleanupInterval: 10 * time.Minute,
		},
		Routing: settingsdomain.RoutingConfig{StickyTTL: time.Hour, MaxAttempts: 3, PreferFreeBuild: true},
	}
	updatedAt, revision, err := repository.Save(ctx, settings, 0)
	if err != nil {
		t.Fatal(err)
	}
	value, storedUpdatedAt, storedRevision, found, err := repository.Get(ctx)
	if err != nil || !found {
		t.Fatalf("saved get found = %v, err = %v", found, err)
	}
	if value.Server != settings.Server || value.Routing != settings.Routing || value.Media != settings.Media || value.ProviderWeb != settings.ProviderWeb || !storedUpdatedAt.Equal(updatedAt) || revision != 1 || storedRevision != revision {
		t.Fatalf("saved value = %#v", value)
	}
	var row runtimeSettingsModel
	if err := database.db.WithContext(ctx).Where("key = ?", runtimeSettingsKey).First(&row).Error; err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{`"version"`, "Statsig", "encryptedStatsigManualValue"} {
		if strings.Contains(row.ValueJSON, forbidden) {
			t.Fatalf("runtime settings contain removed metadata %q: %s", forbidden, row.ValueJSON)
		}
	}
	// Persisted rows from before removal may still contain the obsolete secret.
	// It must not require decryption or change any of the active configuration.
	var oldPayload map[string]any
	if err := json.Unmarshal([]byte(row.ValueJSON), &oldPayload); err != nil {
		t.Fatal(err)
	}
	oldPayload["encryptedStatsigManualValue"] = "obsolete-ciphertext"
	oldWeb := oldPayload["config"].(map[string]any)["ProviderWeb"].(map[string]any)
	oldWeb["StatsigMode"] = "url"
	oldWeb["StatsigSignerURL"] = "https://removed.example.com/sign"
	oldJSON, err := json.Marshal(oldPayload)
	if err != nil {
		t.Fatal(err)
	}
	if err := database.db.WithContext(ctx).Model(&runtimeSettingsModel{}).Where("key = ?", runtimeSettingsKey).Update("value_json", string(oldJSON)).Error; err != nil {
		t.Fatal(err)
	}
	loaded, _, loadedRevision, found, err := repository.Get(ctx)
	if err != nil || !found || loaded.ProviderWeb != settings.ProviderWeb || loaded.Routing != settings.Routing || loadedRevision != revision {
		t.Fatalf("loading existing settings changed active values: %#v, revision=%d, err=%v", loaded, loadedRevision, err)
	}
	if _, _, err := repository.Save(ctx, settings, 0); !errors.Is(err, repositorypkg.ErrConflict) {
		t.Fatalf("stale repository revision error = %v", err)
	}
}

func TestMuseSettingsPasswordMigration(t *testing.T) {
	ctx := t.Context()
	db := openTestDatabase(t)
	repo := NewEncryptedRuntimeSettingsRepository(db, egressOperationsCipher(t))
	row := runtimeSettingsModel{Key: runtimeSettingsKey, Revision: 7, UpdatedAt: time.Now().UTC(),
		ValueJSON: `{"config":{"ProviderMuse":{"Registration":{"OmniMailPassword":"synthetic-marker","gmailOAuthClientSecret":"gmail-marker","MaxConcurrent":1}}}}`}
	if err := db.db.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	for _, rev := range []uint64{7, 8} {
		value, _, revision, found, err := repo.Get(ctx)
		reg := value.ProviderMuse.Registration
		if err != nil || !found || revision != rev || reg.OmniMailPassword != "synthetic-marker" || reg.GmailOAuthClientSecret != "gmail-marker" || reg.MaxConcurrent != 1 {
			t.Fatal("settings changed during migration", err)
		}
		if err := db.db.First(&row).Error; err != nil || strings.Contains(row.ValueJSON, "-marker") ||
			!strings.Contains(row.ValueJSON, "encryptedOmniMailPassword") || !strings.Contains(row.ValueJSON, "encryptedGmailOAuthClientSecret") {
			t.Fatal("both secrets must be encrypted on first read", err)
		}
		if rev == 8 {
			value.ProviderMuse.Registration.OmniMailPassword = ""
		}
		if _, _, err := repo.Save(ctx, value, revision); err != nil {
			t.Fatal(err)
		}
	}
	value, _, _, _, err := repo.Get(ctx)
	if err != nil || value.ProviderMuse.Registration.OmniMailPassword != "" || value.ProviderMuse.Registration.GmailOAuthClientSecret != "gmail-marker" {
		t.Fatal("clear not persisted", err)
	}
}

func TestMusePasswordMigrationPreservesUnknownFields(t *testing.T) {
	db := openTestDatabase(t)
	repo := NewEncryptedRuntimeSettingsRepository(db, egressOperationsCipher(t))
	row := runtimeSettingsModel{Key: runtimeSettingsKey, Revision: 2, UpdatedAt: time.Now().UTC(),
		ValueJSON: `{"future":true,"config":{"other":"value","providerMuse":{"registration":{"omnimailPassword":"synthetic-marker","newID":9007199254740993}}}}`}
	if err := db.db.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err := repo.Get(t.Context()); err != nil {
		t.Fatal(err)
	}
	var stored runtimeSettingsModel
	if err := db.db.First(&stored).Error; err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{`"future":true`, `"other":"value"`, `"newID":9007199254740993`} {
		if !strings.Contains(stored.ValueJSON, field) {
			t.Fatalf("lost %s", field)
		}
	}
	if strings.Contains(stored.ValueJSON, "synthetic-marker") || stored.Revision != row.Revision || !stored.UpdatedAt.Equal(row.UpdatedAt) {
		t.Fatal("migration exposed a password or changed logical settings metadata")
	}
}

func TestMusePasswordMigrationRereadsAfterConflict(t *testing.T) {
	db := openTestDatabase(t)
	repo := NewEncryptedRuntimeSettingsRepository(db, egressOperationsCipher(t))
	row := runtimeSettingsModel{Key: runtimeSettingsKey, Revision: 2, UpdatedAt: time.Now().UTC(),
		ValueJSON: `{"config":{"ProviderMuse":{"Registration":{"OmniMailPassword":"stale-marker"}}}}`}
	if err := db.db.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	// Simulate a concurrent settings edit clearing the password just before
	// migration. The CAS update affects zero rows.
	if err := db.db.Exec(`CREATE TRIGGER replace_settings BEFORE UPDATE OF value_json ON runtime_settings
		WHEN NEW.revision = OLD.revision BEGIN
		UPDATE runtime_settings SET revision=3, value_json='{"config":{"ProviderMuse":{"Registration":{"MaxConcurrent":3}}}}' WHERE key=OLD.key;
		SELECT RAISE(IGNORE);
		END`).Error; err != nil {
		t.Fatal(err)
	}
	value, _, rev, found, err := repo.Get(t.Context())
	if err != nil || !found || rev != 3 || value.ProviderMuse.Registration.OmniMailPassword != "" || value.ProviderMuse.Registration.MaxConcurrent != 3 {
		t.Fatalf("stale settings published after migration conflict, rev=%d, err=%v", rev, err)
	}
}

func TestMuseSettingsMixedSecrets(t *testing.T) {
	db := openTestDatabase(t)
	cipher := egressOperationsCipher(t)
	repo := NewEncryptedRuntimeSettingsRepository(db, cipher)
	encrypted, err := cipher.Encrypt("existing-marker")
	if err != nil {
		t.Fatal(err)
	}
	row := runtimeSettingsModel{Key: runtimeSettingsKey, Revision: 1, UpdatedAt: time.Now().UTC(),
		ValueJSON: `{"encryptedGmailOAuthClientSecret":"` + encrypted + `","config":{"ProviderMuse":{"Registration":{"OmniMailPassword":"legacy-marker"}}}}`}
	if err := db.db.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err := NewRuntimeSettingsRepository(db).Get(t.Context()); err == nil {
		t.Fatal("accepted credentials without a cipher")
	}
	cfg, _, _, _, err := repo.Get(t.Context())
	if err != nil || cfg.ProviderMuse.Registration.GmailOAuthClientSecret != "existing-marker" || cfg.ProviderMuse.Registration.OmniMailPassword != "legacy-marker" {
		t.Fatal("mixed credentials failed to load", err)
	}
	var stored runtimeSettingsModel
	if err := db.db.First(&stored).Error; err != nil || !strings.Contains(stored.ValueJSON, encrypted) || strings.Contains(stored.ValueJSON, "-marker") {
		t.Fatal("migration modified an existing ciphertext or exposed a secret", err)
	}
}

func TestMuseSettingsRejectBrokenSecretBeforeMigration(t *testing.T) {
	db := openTestDatabase(t)
	repo := NewEncryptedRuntimeSettingsRepository(db, egressOperationsCipher(t))
	row := runtimeSettingsModel{Key: runtimeSettingsKey, Revision: 1, UpdatedAt: time.Now().UTC(),
		ValueJSON: `{"encryptedGmailOAuthClientSecret":"bad","config":{"ProviderMuse":{"Registration":{"OmniMailPassword":"legacy-marker"}}}}`}
	if err := db.db.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	if _, _, _, _, err := repo.Get(t.Context()); err == nil || strings.Contains(err.Error(), "legacy-marker") {
		t.Fatal("broken credential must fail without exposing the legacy value")
	}
	var stored runtimeSettingsModel
	if err := db.db.First(&stored).Error; err != nil || stored.ValueJSON != row.ValueJSON {
		t.Fatal("failed read partially migrated credentials", err)
	}
}

func TestChatGPTRegistrationSettingsRepositoryRoundTrip(t *testing.T) {
	ctx := context.Background()
	database, err := OpenSQLite(ctx, filepath.Join(t.TempDir(), "chatgpt-settings.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if err := database.InitializeSchema(ctx); err != nil {
		t.Fatal(err)
	}
	repo := NewChatGPTRegistrationSettingsRepository(database)
	if _, found, err := repo.Get(ctx); err != nil || found {
		t.Fatalf("initial get found=%v err=%v", found, err)
	}
	want := settingsdomain.ChatGPTRegistrationSettings{
		Enabled: true, TargetAvailable: 12, BatchSize: 3, IntervalSeconds: 45,
		EmailProvider: "icloud", ProxyProfileID: 7, Domain: "example.test", LoginExisting: true,
		Basis: "image_quota", TargetImageQuota: 24, ImageQuotaPerAccount: 3,
	}
	if err := repo.Save(ctx, want); err != nil {
		t.Fatal(err)
	}
	got, found, err := repo.Get(ctx)
	if err != nil || !found {
		t.Fatalf("get found=%v err=%v", found, err)
	}
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	want.TargetAvailable = 20
	if err := repo.Save(ctx, want); err != nil {
		t.Fatal(err)
	}
	got, found, err = repo.Get(ctx)
	if err != nil || !found || got.TargetAvailable != 20 {
		t.Fatalf("updated get = %+v found=%v err=%v", got, found, err)
	}
}

func TestChatGPTTaskStoreRoundTripAndDeleteFinished(t *testing.T) {
	ctx := context.Background()
	database, err := OpenSQLite(ctx, filepath.Join(t.TempDir(), "chatgpt-tasks.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer database.Close()
	if err := database.InitializeSchema(ctx); err != nil {
		t.Fatal(err)
	}
	store := NewChatGPTTaskStore(database)
	now := time.Now().UTC()
	done := repositorypkg.ChatGPTTaskRecord{ID: "task-done", State: "done", Step: "注册完成", Email: "a@example.com", EmailProvider: "icloud", AccountID: 11, Logs: []string{"line1"}, CreatedAt: now, UpdatedAt: now}
	running := repositorypkg.ChatGPTTaskRecord{ID: "task-running", State: "running", Step: "检测代理", Email: "b@example.com", EmailProvider: "omnimail", Logs: []string{"line2"}, CreatedAt: now.Add(time.Second), UpdatedAt: now}
	for _, record := range []repositorypkg.ChatGPTTaskRecord{done, running} {
		if err := store.Upsert(ctx, record); err != nil {
			t.Fatal(err)
		}
	}
	got, found, err := store.Get(ctx, "task-done")
	if err != nil || !found || got.AccountID != 11 || len(got.Logs) != 1 || got.Logs[0] != "line1" {
		t.Fatalf("get done = %+v found=%v err=%v", got, found, err)
	}
	rows, err := store.List(ctx, 0)
	if err != nil || len(rows) != 2 || rows[0].ID != "task-running" {
		t.Fatalf("list = %+v err=%v", rows, err)
	}
	deleted, err := store.DeleteFinished(ctx)
	if err != nil || deleted != 1 {
		t.Fatalf("deleted=%d err=%v", deleted, err)
	}
	rows, err = store.List(ctx, 0)
	if err != nil || len(rows) != 1 || rows[0].ID != "task-running" {
		t.Fatalf("remaining = %+v err=%v", rows, err)
	}
}
