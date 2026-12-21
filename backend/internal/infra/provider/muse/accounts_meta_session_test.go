package muse

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/chenyme/grok2api/backend/internal/infra/provider"
)

func TestParseImportedCredentialsPreservesThirdPartyMetaSession(t *testing.T) {
	data := `{"email":"old@example.com","bound_email":"old@example.com","frl_access_token":"frl-third-party","browser":"macos-intel","cookies":[` +
		`{"name":"hatch_sess","value":"sess","domain":".muse.ai","path":"/"},` +
		`{"name":"datr","value":"meta-datr","domain":".auth.meta.com","path":"/"},` +
		`{"name":"__Host-hatch_one_tap","value":"one","domain":"auth.meta.com","path":"/"}]}`
	var adapter Adapter
	seeds, err := adapter.ParseImportedCredentials([]byte(data))
	if err != nil || len(seeds) != 1 {
		t.Fatalf("parse: %v seeds=%#v", err, seeds)
	}
	seed := seeds[0]
	if seed.State["frl_access_token"] != "frl-third-party" || seed.State["bound_email"] != "old@example.com" {
		t.Fatalf("state = %#v", seed.State)
	}
	var meta []cookie
	if err := json.Unmarshal([]byte(seed.State["meta_cookies"]), &meta); err != nil || cookieValue(meta, "datr") != "meta-datr" || cookieValue(meta, "__Host-hatch_one_tap") != "one" {
		t.Fatalf("meta cookies = %#v err=%v", meta, err)
	}
	var museJar []cookie
	if err := json.Unmarshal([]byte(seed.RefreshToken), &museJar); err != nil || cookieValue(museJar, "datr") != "" || cookieValue(museJar, "hatch_sess") != "sess" {
		t.Fatalf("muse jar leaked meta cookies: %#v err=%v", museJar, err)
	}
	out, err := adapter.MarshalCredentials([]provider.CredentialSeed{seed})
	if err != nil || !strings.Contains(string(out), "frl-third-party") || !strings.Contains(string(out), "meta-datr") {
		t.Fatalf("marshal: %s err=%v", out, err)
	}
}
