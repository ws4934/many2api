package account

import (
	"bytes"
	"encoding/json"
	"testing"

	accountdomain "github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/infra/provider/muse"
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
