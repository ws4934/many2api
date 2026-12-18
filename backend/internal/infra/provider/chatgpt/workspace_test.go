package chatgpt

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/chenyme/grok2api/backend/internal/infra/provider"
)

func workspaceToken(id, plan string) string {
	return testJWT(map[string]any{"https://api.openai.com/auth": map[string]any{"chatgpt_user_id": "user-1", "chatgpt_account_id": id, "chatgpt_plan_type": plan}})
}

func TestImportSelectsBoundWorkspaceInsteadOfPersonalDefault(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/backend-api/me":
			_, _ = w.Write([]byte(`{"id":"user-1","email":"user@example.test"}`))
		case "/backend-api/accounts/check/v4-2023-04-27":
			_, _ = w.Write([]byte(`{"accounts":{"default":{"account":{"account_id":"personal","plan_type":"free"}},"org":{"account":{"account_id":"group","plan_type":"Team"}},"second":{"account":{"plan_type":"business"}}}}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer server.Close()
	a, _ := newTestAdapter(t, server)
	for _, tc := range []struct{ input, id, plan string }{
		{`{"access_token":"` + workspaceToken("group", "") + `"}`, "group", "team"},
		{`{"access_token":"AT","id_token":"` + workspaceToken("group", "TEAM") + `"}`, "group", "team"},
		{`{"accessToken":"AT","account":{"id":"group"}}`, "group", "team"},
		{`{"account_id":"group","credentials":{"access_token":"AT"}}`, "group", "team"},
		{`{"credentials":{"access_token":"AT","chatgpt_account_id":"second"}}`, "second", "business"},
		{`{"account_id":42,"account":"legacy","access_token":"AT"}`, "personal", "free"},
		{`{"access_token":"AT","plan_type":"team"}`, "personal", "free"},
		{`{"access_token":"` + workspaceToken("personal", "free") + `","id_token":"` + workspaceToken("group", "team") + `"}`, "personal", "free"},
	} {
		seeds, err := a.ParseImportedCredentials([]byte(tc.input))
		if err != nil {
			t.Fatal(err)
		}
		seed, err := a.PrepareImportedCredential(t.Context(), seeds[0])
		if err != nil || seed.TeamID != tc.id || seed.Plan != tc.plan {
			t.Fatalf("got %q/%q want %q/%q: %v", seed.TeamID, seed.Plan, tc.id, tc.plan, err)
		}
		encoded, err := a.MarshalCredentials([]provider.CredentialSeed{seed})
		if err != nil {
			t.Fatal(err)
		}
		again, err := a.ParseImportedCredentials(encoded)
		if err != nil || again[0].TeamID != tc.id {
			t.Fatalf("workspace not preserved on export: %v", err)
		}
	}
}

func TestTeamCodexImageRoutesUseSameWorkspace(t *testing.T) {
	const native = "codex-gpt-image-2.6-sunburst"
	var requests []*http.Request
	var bodies []map[string]any
	a, assets := newTestAdapter(t, codexUpstream(t, &requests, &bodies))
	cred := testCredential(t, a, credentials{AccessToken: "AT", IDToken: workspaceToken("team-ws", " Team ")})
	cred.Plan = "free"
	metadata := a.CredentialMetadata(cred)
	if metadata.WorkspaceID != "team-ws" || metadata.Plan != "team" {
		t.Fatalf("metadata=%+v", metadata)
	}
	models := a.NormalizeAccountModelCapabilities([]string{"auto"}, nil, cred)
	registry := provider.NewRegistry(a)
	if n := registry.ImageQuotaDebit(cred.Provider, a.QuotaMode(native), provider.ImageRequestOptions{Count: 1}, 1); n != 0 {
		t.Fatal("one image must not subtract one percentage point")
	}
	if n := registry.ImageQuotaDebit(cred.Provider, a.QuotaMode("gpt-image-2.6-sunburst"), provider.ImageRequestOptions{Count: 1}, 1); n != 1 {
		t.Fatal("Web quota debit changed")
	}
	if !slices.Contains(models, native) {
		t.Fatal("missing Codex image route")
	}
	c, err := a.decrypt(cred)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = a.codexQuotaWindows(t.Context(), cred, c, time.Now()); err != nil {
		t.Fatal(err)
	}
	uri := "data:image/png;base64," + base64.StdEncoding.EncodeToString(testPNG())
	response, err := a.EditImage(t.Context(), provider.ImageEditRequest{Credential: cred, Model: native, Prompt: "test", ImageURLs: []string{uri}, Size: "1024x1024", Quality: "high"})
	if err != nil || response.StatusCode != 200 || assets.saved != 1 {
		t.Fatalf("edit: %v", err)
	}
	response.Body.Close()
	if len(requests) != 2 || requests[1].URL.Path != "/backend-api/codex/images/edits" || bodies[1]["model"] != "gpt-image-2.6-sunburst" || bodies[1]["quality"] != "high" || bodies[1]["size"] != "1024x1024" {
		t.Fatalf("requests=%d", len(requests))
	}
	for _, req := range requests {
		if req.Header.Get("ChatGPT-Account-ID") != "team-ws" {
			t.Fatalf("wrong workspace for %s", req.URL.Path)
		}
	}
	free := testCredential(t, a, credentials{AccessToken: workspaceToken("personal", "free"), IDToken: workspaceToken("team-ws", "team")})
	free.Plan = "team"
	if slices.Contains(a.NormalizeAccountModelCapabilities([]string{"auto", native}, nil, free), native) {
		t.Fatal("free login inherited paid route")
	}
}

func TestTeamQuotaAndWebUseBoundWorkspace(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("ChatGPT-Account-ID") != "group" {
			t.Errorf("wrong workspace: %s", r.URL.Path)
		}
		switch r.URL.Path {
		case "/backend-api/conversation/init":
			_, _ = w.Write([]byte(`{"limits_progress":[{"feature_name":"image_gen","remaining":3}]}`))
		case "/backend-api/wham/usage":
			_, _ = w.Write([]byte(`{"plan_type":"business","rate_limit":{"allowed":true,"primary_window":{"used_percent":99.8,"reset_at":1999999999},"secondary_window":{"used_percent":99.2,"reset_at":2099999999}}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	a, _ := newTestAdapter(t, server)
	cred := testCredential(t, a, credentials{AccessToken: workspaceToken("group", "business")})
	res, err := a.SyncQuota(t.Context(), cred)
	if err != nil || len(res.Windows) != 4 {
		t.Fatalf("windows %v err %v", res.Windows, err)
	}
	route := res.Windows[3]
	if route.Mode != quotaModeCodex || route.Remaining != 1 || route.UsagePercent != 99.8 {
		t.Fatalf("route=%+v", route)
	}
}

func TestProMaxUsesScopedCodexPlan(t *testing.T) {
	for _, plan := range []string{"promax", "Pro Max", "pro_max", "chatgptpromaxplan"} {
		if !codexPlan(plan) || normalizePlan(plan) != "promax" {
			t.Fatalf("unrecognized plan: %s", plan)
		}
	}
	if codexPlan("free") || codexPlan("unknown") {
		t.Fatal("unverified plan entitled")
	}
}
