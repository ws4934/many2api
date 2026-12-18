package gateway

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
)

type rejectedImageFixture struct {
	*asyncImageAdapter
	failure error
}

func (a *rejectedImageFixture) GenerateImage(_ context.Context, r provider.ImageGenerationRequest) (*provider.Response, error) {
	a.record(r.Model)
	if a.failure != nil {
		return nil, a.failure
	}
	return &provider.Response{StatusCode: 429, Header: http.Header{"Retry-After": {"120"}}, RateLimit: &provider.RateLimitMetadata{Scope: provider.RateLimitScopeQuota}, Body: io.NopCloser(strings.NewReader(`{"error":{"code":"rate_limit_exceeded"}}`))}, nil
}

func TestCodexImageQuotaIsolatedBeforeFirstSnapshot(t *testing.T) {
	f := newImageJobFixture(t, 1)
	ctx := t.Context()
	id := f.accounts[0].ID
	repo := f.service.selector.accounts
	now := time.Now().UTC()
	setChatGPTQuota(t, f, "image_gen", 9)
	f.service.providers = provider.NewRegistry(&rejectedImageFixture{asyncImageAdapter: f.adapter})
	var logs bytes.Buffer
	f.service.SetLogger(slog.New(slog.NewJSONHandler(&logs, nil)))
	res, _ := f.service.GenerateImage(ctx, ImageInput{ClientKey: f.key, RequestID: "req-quota", PublicModel: "codex-gpt-image-2", Prompt: "fox", Count: 1})
	if res != nil {
		res.Body.Close()
	}
	values, err := repo.GetQuotaWindows(ctx, []uint64{id})
	if err != nil {
		t.Fatal(err)
	}
	windows := map[string]account.QuotaWindow{}
	for _, w := range values[id] {
		windows[w.Mode] = w
	}
	codex := windows["codex"]
	if len(windows) != 2 || windows["image_gen"].Remaining != 9 || codex.Remaining != 0 || codex.UsagePercent != 100 || codex.ResetAt == nil || codex.ResetAt.Before(now.Add(119*time.Second)) || codex.ResetAt.After(time.Now().Add(121*time.Second)) {
		t.Fatalf("windows=%+v log=%s", windows, logs.String())
	}
	f.service.selector.UpdateImageCapacityWait(time.Millisecond)
	again, secondErr := f.service.GenerateImage(ctx, ImageInput{ClientKey: f.key, RequestID: "req-quota-next", PublicModel: "codex-gpt-image-2", Prompt: "fox", Count: 1})
	if again != nil {
		again.Body.Close()
	}
	if secondErr == nil {
		t.Error("exhausted Codex account was selected again")
	}
	if len(f.adapter.Calls()) != 1 || strings.Count(logs.String(), "image_quota_exhausted") != 1 || !strings.Contains(logs.String(), "req-quota") {
		t.Fatalf("calls=%v log=%s", f.adapter.Calls(), logs.String())
	}
}

func TestImageStageFailureLoggedOnceWithContext(t *testing.T) {
	f := newImageJobFixture(t, 1)
	f.service.providers = provider.NewRegistry(&rejectedImageFixture{asyncImageAdapter: f.adapter, failure: &provider.ImageStageError{Stage: "prepare", DurationMS: 223, Cause: errors.New("missing token")}})
	var logs bytes.Buffer
	f.service.SetLogger(slog.New(slog.NewJSONHandler(&logs, nil)))
	_, err := f.service.GenerateImage(t.Context(), ImageInput{ClientKey: f.key, RequestID: "image-stage-id", PublicModel: "gpt-image-2", Prompt: "fox", Count: 1})
	if err == nil || len(f.adapter.Calls()) != 1 {
		t.Fatalf("calls=%v err=%v", f.adapter.Calls(), err)
	}
	for _, field := range []string{"image_upstream_failed", `"account_id":`, `"provider":"chatgpt"`, `"stage":"prepare"`, `"duration_ms":223`, `"request_id":"image-stage-id"`} {
		if strings.Count(logs.String(), field) != 1 {
			t.Errorf("missing/duplicate %s in %s", field, logs.String())
		}
	}
}
