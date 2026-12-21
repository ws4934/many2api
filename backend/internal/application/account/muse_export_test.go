package account

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"

	accountdomain "github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
	"github.com/chenyme/grok2api/backend/internal/infra/provider/muse"
	"github.com/chenyme/grok2api/backend/internal/repository"
)

func TestMuseDownloadOmitsForeignCredentials(t *testing.T) {
	ctx := t.Context()
	fixture := newLifecycleFixture(t, &muse.Adapter{})
	const jar = `[{"name":"hatch_sess","value":"muse-fixture","domain":".muse.ai"},{"name":"mixed","value":"private-mixed","domain":"auth.meta.com"}]`
	encrypted, err := fixture.cipher.Encrypt(jar)
	if err != nil {
		t.Fatal(err)
	}
	state, err := fixture.service.encryptCredentialState(map[string]string{
		"browser": "macos-intel", "bound_email": "sample@example.invalid",
		"frl_access_token": "private-token",
		"meta_cookies":     `[{"name":"session","value":"private-cookie","domain":".meta.com"}]`,
	})
	if err != nil {
		t.Fatal(err)
	}
	const source = accountdomain.ProviderMuse
	row, _, err := fixture.accounts.UpsertByIdentity(ctx, accountdomain.Credential{
		Provider: source, Name: "sample", SourceKey: "export-fixture", AuthType: accountdomain.AuthTypeOAuth,
		EncryptedRefreshToken: encrypted, EncryptedAccessToken: encrypted, EncryptedState: state,
		AuthStatus: accountdomain.AuthStatusActive, MaxConcurrent: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	check := func(result ExportResult, err error) {
		t.Helper()
		if err != nil || result.Count != 1 {
			t.Fatalf("download count %d, err %v", result.Count, err)
		}
		for _, forbidden := range []string{"private-", "meta.com", "frl_access_token", "meta_cookies"} {
			if bytes.Contains(result.Data, []byte(forbidden)) {
				t.Fatal("download included third-party session material")
			}
		}
		var doc struct {
			Browser string
			Cookies []struct{ Name, Value string }
		}
		if json.Unmarshal(result.Data, &doc) != nil || doc.Browser != "macos-intel" || len(doc.Cookies) != 1 || doc.Cookies[0].Name != "hatch_sess" || doc.Cookies[0].Value != "muse-fixture" {
			t.Fatal("Muse download lost its original fields")
		}
	}
	check(fixture.service.ExportProviderCredentials(ctx, source))
	check(fixture.service.ExportProviderCredentialsByIDs(ctx, source, []uint64{row.ID}))
	page, err := fixture.service.ExportProviderCredentialsCursor(ctx, source, 0, 0, 1)
	check(page.ExportResult, err)
}

// Substitute only the remote verification step. Parsing, encryption, account
// matching, export filtering and persistence use the production implementations.
type offlineMuseImport struct {
	*muse.Adapter
	vmID string
}

func (a *offlineMuseImport) PrepareImportedCredential(_ context.Context, seed provider.CredentialSeed) (provider.CredentialSeed, error) {
	seed.UserID = a.vmID
	return seed, nil
}

func TestMuseReimportKeepsPrivateBinding(t *testing.T) {
	ctx := t.Context()
	const source = accountdomain.ProviderMuse
	adapter := &offlineMuseImport{Adapter: &muse.Adapter{}, vmID: "fixture-vm"}
	f := newLifecycleFixture(t, adapter)
	const current = "current@example.invalid"
	const old = "older@example.invalid"
	const jar = `[{"name":"hatch_sess","value":"initial","domain":".muse.ai"}]`
	seed := provider.CredentialSeed{Provider: source, AuthType: accountdomain.AuthTypeOAuth, UserID: adapter.vmID,
		Name: "sample", Email: current, SourceKey: "before-rotation", AccessToken: jar, RefreshToken: jar,
		State: map[string]string{"browser": "macos-intel", "bound_email": current, "frl_account_id": "fixture-id",
			"frl_access_token": "private-token", "meta_cookies": `[{"name":"session","value":"private-cookie","domain":".meta.com"}]`}}
	saved, err := f.service.persistImportedSeed(ctx, seed)
	if err != nil || !saved.Created {
		t.Fatal("create fixture", err)
	}
	download := func() []byte {
		t.Helper()
		out, err := f.service.ExportProviderCredentialsByIDs(ctx, source, []uint64{saved.ID})
		if err != nil || out.Count != 1 || bytes.Contains(out.Data, []byte("private-")) || bytes.Contains(out.Data, []byte("fixture-id")) {
			t.Fatal("unsafe or incomplete export", err)
		}
		return out.Data
	}
	reimport := func(data []byte) {
		t.Helper()
		result, err := f.service.ImportCredentialDocumentsWithProgress(ctx, source, [][]byte{data}, nil, nil)
		if err != nil || result.Updated != 1 || len(result.AccountIDs) != 1 || result.AccountIDs[0] != saved.ID {
			t.Fatal("expected in-place update", err)
		}
	}
	check := func(wantToken string) {
		t.Helper()
		row, state, err := f.service.GetCredentialState(ctx, saved.ID)
		if err != nil || row.Email != current || state["bound_email"] != current || state["frl_account_id"] != "fixture-id" ||
			state["frl_access_token"] != wantToken || state["meta_cookies"] != seed.State["meta_cookies"] || row.UserID != seed.UserID {
			t.Fatal("reimport changed local account or lost binding credentials", err)
		}
	}
	data := download()
	reimport(data)
	check("private-token")
	stale := bytes.ReplaceAll(data, []byte(current), []byte(old))
	reimport(bytes.ReplaceAll(stale, []byte("initial"), []byte("rotated")))
	check("private-token")
	if !bytes.Contains(download(), []byte("rotated")) {
		t.Fatal("new Muse cookie was not persisted")
	}
	reimport([]byte(`{"cookie":"hatch_sess=partial","frl_access_token":"private-new","browser":"macos-intel"}`))
	check("private-new")
	reimport([]byte("hatch_sess=bare"))
	check("private-new")
	adapter.vmID = "different-vm"
	_, err = f.service.ImportCredentialDocumentsWithProgress(ctx, source, [][]byte{[]byte("hatch_sess=bare")}, nil, nil)
	if !errors.Is(err, repository.ErrConflict) {
		t.Fatal("conflicting VM identity accepted", err)
	}
	check("private-new")
	if !bytes.Contains(download(), []byte("bare")) {
		t.Fatal("cookie-only import was not saved")
	}
}
