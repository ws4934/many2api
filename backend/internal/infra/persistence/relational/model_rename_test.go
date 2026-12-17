package relational

import (
	"testing"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/domain/model"
)

// Exercise the same save and catalog sync paths as the admin and startup.
func TestCatalogRenameSurvivesRestart(t *testing.T) {
	ctx := t.Context()
	db := openTestDatabase(t)
	repo := NewModelRepository(db)
	const p = account.ProviderMuse
	catalog := []model.Route{
		{Provider: p, PublicID: "muse-video", UpstreamModel: "muse-video", Capability: model.CapabilityVideo, Enabled: true},
	}
	if err := repo.ReplaceProviderRoutes(ctx, p, catalog); err != nil {
		t.Fatal(err)
	}
	route, err := repo.GetByPublicIDIncludingDisabled(ctx, "muse-video")
	if err != nil {
		t.Fatal(err)
	}
	credential, _, err := NewAccountRepository(db).UpsertByIdentity(ctx, account.Credential{
		Provider: p, Name: "test", SourceKey: "muse:test", EncryptedAccessToken: testEncryptedToken, Enabled: true, AuthStatus: account.AuthStatusActive,
	})
	if err != nil {
		t.Fatal(err)
	}
	bindings := []uint64{credential.ID}
	route.PublicID, route.Enabled = "studio", false
	if _, err := repo.Update(ctx, route, &bindings); err != nil {
		t.Fatal(err)
	}
	if err := db.InitializeSchema(ctx); err != nil {
		t.Fatal(err)
	}
	catalog = append(catalog, model.Route{Provider: p, PublicID: "muse-video-2.0", UpstreamModel: "muse-video-2.0", Capability: model.CapabilityVideo, Enabled: true})
	for range 2 {
		if err := repo.ReplaceProviderRoutes(ctx, p, catalog); err != nil {
			t.Fatal(err)
		}
		got, err := repo.Get(ctx, route.ID)
		if err != nil || got.PublicID != "muse/studio" || got.Enabled || len(got.BoundAccountIDs) != 1 || got.BoundAccountIDs[0] != credential.ID {
			t.Fatalf("renamed route after restart = %+v, %v", got, err)
		}
		old, err := repo.GetByPublicIDIncludingDisabled(ctx, "muse-video")
		if err != nil || old.ID != route.ID {
			t.Fatalf("old name = %+v, %v", old, err)
		}
		if _, err := repo.GetByPublicIDIncludingDisabled(ctx, "muse-video-2.0"); err != nil {
			t.Fatal(err)
		}
	}
	// The provider can change either identifier without losing the override.
	catalog[0].UpstreamModel = "new-protocol"
	if err := repo.ReplaceProviderRoutes(ctx, p, catalog); err != nil {
		t.Fatal(err)
	}
	catalog[0].PublicID = "new-default"
	if err := repo.ReplaceProviderRoutes(ctx, p, catalog); err != nil {
		t.Fatal(err)
	}
	got, err := repo.Get(ctx, route.ID)
	if err != nil || got.PublicID != "muse/studio" || got.UpstreamModel != "new-protocol" {
		t.Fatalf("catalog migration = %+v, %v", got, err)
	}
	// An explicit return to the default opts back into catalog renames.
	got.PublicID = "new-default"
	if _, err := repo.Update(ctx, got, nil); err != nil {
		t.Fatal(err)
	}
	catalog[0].PublicID = "next-default"
	if err := repo.ReplaceProviderRoutes(ctx, p, catalog); err != nil {
		t.Fatal(err)
	}
	got, err = repo.Get(ctx, route.ID)
	if err != nil || got.PublicID != "muse/next-default" {
		t.Fatalf("reset to default = %+v, %v", got, err)
	}
}

func TestRenamedCapabilitiesAreNotRecreated(t *testing.T) {
	ctx := t.Context()
	db := openTestDatabase(t)
	repo := NewModelRepository(db)
	const p = account.ProviderChatGPT
	catalog := []model.Route{
		{Provider: p, PublicID: "gpt-image-2", UpstreamModel: "gpt-image-2", Capability: model.CapabilityImage, Origin: model.OriginCatalog, Enabled: true},
		{Provider: p, PublicID: "gpt-image-2", UpstreamModel: "gpt-image-2", Capability: model.CapabilityImageEdit, Origin: model.OriginCatalog, Enabled: true},
	}
	if err := repo.UpsertRoutes(ctx, catalog); err != nil {
		t.Fatal(err)
	}
	img, err := repo.GetByPublicIDIncludingDisabled(ctx, "gpt-image-2")
	if err != nil {
		t.Fatal(err)
	}
	img.PublicID = "my-image"
	if _, err := repo.Update(ctx, img, nil); err != nil {
		t.Fatal(err)
	}
	// The edit route still holds the default name, so there is no old-name alias.
	if err := repo.UpsertDiscovered(ctx, p, []string{"gpt-image-2"}); err != nil {
		t.Fatal(err)
	}
	if err := repo.UpsertRoutes(ctx, catalog); err != nil {
		t.Fatal(err)
	}
	var rows []modelRouteModel
	if err := db.db.Order("id").Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].ID != img.ID || rows[0].PublicID != "chatgpt/my-image" || rows[1].PublicID != "chatgpt/gpt-image-2" {
		t.Fatalf("after sync: %+v", rows)
	}
	edit := catalog[1]
	edit.ID, edit.PublicID = rows[1].ID, "my-edit"
	if _, err := repo.Update(ctx, edit, nil); err != nil {
		t.Fatal(err)
	}
	if err := repo.UpsertRoutes(ctx, catalog); err != nil {
		t.Fatal(err)
	}
}

// Upgrade a real pre-column SQLite table. Single-capability renames leave
// aliases; renaming just one member of a group does not.
func TestLegacyCatalogRenameUpgrade(t *testing.T) {
	ctx := t.Context()
	db := openTestDatabase(t)
	repo := NewModelRepository(db)
	const p = account.ProviderMuse
	catalog := []model.Route{
		{Provider: p, PublicID: "muse-video", UpstreamModel: "muse-video", Capability: model.CapabilityVideo, Enabled: true},
		{Provider: p, PublicID: "muse-image", UpstreamModel: "muse-image", Capability: model.CapabilityImage, Enabled: true},
		{Provider: p, PublicID: "muse-image", UpstreamModel: "muse-image", Capability: model.CapabilityImageEdit, Enabled: true},
	}
	if err := repo.ReplaceProviderRoutes(ctx, p, catalog); err != nil {
		t.Fatal(err)
	}
	var rows []modelRouteModel
	if err := db.db.Order("id").Find(&rows).Error; err != nil {
		t.Fatal(err)
	}
	if len(rows) != 3 {
		t.Fatal(rows)
	}
	for index, name := range []string{"muse-video-2.0", "custom-image"} {
		route := toModelDomain(rows[index])
		route.PublicID = name
		if _, err := repo.Update(ctx, route, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.db.Exec("ALTER TABLE model_routes DROP COLUMN catalog_public_id").Error; err != nil {
		t.Fatal(err)
	}
	if err := db.InitializeSchema(ctx); err != nil {
		t.Fatal(err)
	}
	// A later release introduces the exact name the operator already chose.
	catalog = append([]model.Route{{Provider: p, PublicID: "muse-video-2.0", UpstreamModel: "muse-video-2.0", Capability: model.CapabilityVideo, Enabled: true}}, catalog...)
	for range 2 {
		if err := repo.ReplaceProviderRoutes(ctx, p, catalog); err != nil {
			t.Fatal(err)
		}
		for index, want := range []string{"muse/muse-video-2.0", "muse/custom-image", "muse/muse-image"} {
			got, err := repo.Get(ctx, rows[index].ID)
			if err != nil || got.PublicID != want || got.UpstreamModel != rows[index].UpstreamModel {
				t.Fatalf("row %d = %+v, %v", index, got, err)
			}
		}
	}
	// Releasing the name allows the next sync to install the new product.
	video := toModelDomain(rows[0])
	video.PublicID = "studio"
	if _, err := repo.Update(ctx, video, nil); err != nil {
		t.Fatal(err)
	}
	if err := repo.ReplaceProviderRoutes(ctx, p, catalog); err != nil {
		t.Fatal(err)
	}
	got, err := repo.GetByPublicIDIncludingDisabled(ctx, "muse-video-2.0")
	if err != nil || got.ID == video.ID || got.UpstreamModel != "muse-video-2.0" {
		t.Fatalf("new product = %+v, %v", got, err)
	}
}
