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
	const marker = "synthetic-marker"
	row := runtimeSettingsModel{Key: runtimeSettingsKey, Revision: 7, UpdatedAt: time.Now().UTC(),
		ValueJSON: `{"config":{"ProviderMuse":{"Registration":{"OmniMailPassword":"synthetic-marker","MaxConcurrent":1}}}}`}
	if err := db.db.Create(&row).Error; err != nil {
		t.Fatal(err)
	}
	for _, rev := range []uint64{7, 8} {
		value, _, revision, found, err := repo.Get(ctx)
		if err != nil || !found || revision != rev || value.ProviderMuse.Registration.OmniMailPassword != marker || value.ProviderMuse.Registration.MaxConcurrent != 1 {
			t.Fatal("settings changed during migration", err)
		}
		if err := db.db.First(&row).Error; err != nil || strings.Contains(row.ValueJSON, marker) || !strings.Contains(row.ValueJSON, "encryptedOmniMailPassword") {
			t.Fatal("password not encrypted", err)
		}
		if rev == 8 {
			value.ProviderMuse.Registration.OmniMailPassword = ""
		}
		if _, _, err := repo.Save(ctx, value, revision); err != nil {
			t.Fatal(err)
		}
	}
	value, _, _, _, err := repo.Get(ctx)
	if err != nil || value.ProviderMuse.Registration.OmniMailPassword != "" {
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
