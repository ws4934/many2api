package chatgpt

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenyme/grok2api/backend/internal/infra/provider"
)

func TestWebImagePrepareRetryBoundary(t *testing.T) {
	for _, tc := range []struct {
		name, body                  string
		prepares, submitted, status int
	}{
		{"retry once", "{}", 2, 1, 200},
		{"explicit acknowledgement", `{"status":"ready"}`, 1, 1, 200},
		{"nested", `{"data":{"conduitToken":"nested"}}`, 1, 1, 200},
		{"negative", `{"success":false}`, 1, 0, 422},
		{"error with acknowledgement", `{"success":true,"error":{"message":"blocked"}}`, 1, 0, 422},
		{"reject quota", `{"error":{"type":"usage_limit_reached","resets_in_seconds":180}}`, 1, 0, 429},
		{"refusal", `{"detail":"request rejected"}`, 1, 0, 422},
		{"missing twice", "{}", 2, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var prepares, submits atomic.Int32
			base := imageUpstream(t, "", 0, &submits)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/backend-api/f/conversation/prepare" && (prepares.Add(1) == 1 || tc.submitted == 0) {
					_, _ = io.WriteString(w, tc.body)
					return
				}
				if r.URL.Path == "/backend-api/f/conversation" {
					if tc.name == "explicit acknowledgement" && r.Header.Get("X-Conduit-Token") != "" {
						t.Error("invented conduit token")
					}
					if tc.name == "nested" && r.Header.Get("X-Conduit-Token") != "nested" {
						t.Error("missing nested token")
					}
				}
				base.Config.Handler.ServeHTTP(w, r)
			}))
			defer server.Close()
			a, _ := newTestAdapter(t, server)
			var logs bytes.Buffer
			a.SetLogger(slog.New(slog.NewJSONHandler(&logs, nil)))
			res, err := a.GenerateImage(t.Context(), provider.ImageGenerationRequest{Model: "gpt-image-2", Prompt: "fox", Credential: testCredential(t, a, credentials{AccessToken: "AT"})})
			if tc.status == 0 {
				var stage *provider.ImageStageError
				if !errors.Is(err, errMissingConduit) || !errors.As(err, &stage) || stage.Stage != "prepare" || bytes.Contains(logs.Bytes(), []byte("chatgpt_image_stage_failed")) {
					t.Fatalf("err=%v logs=%s", err, logs.String())
				}
			} else {
				if err != nil || res == nil || res.StatusCode != tc.status {
					t.Fatalf("response=%+v err=%v", res, err)
				}
				res.Body.Close()
			}
			if int(prepares.Load()) != tc.prepares || int(submits.Load()) != tc.submitted {
				t.Fatalf("prepare=%d submit=%d", prepares.Load(), submits.Load())
			}
		})
	}
}

func TestWebImageStructuredEvents(t *testing.T) {
	var ids []string
	var id string
	for _, raw := range []string{
		`{"conversation_id":"conv","message":{"author":{"role":"user"},"content":{"asset_pointer":"file-service://file_input123"}}}`,
		`{"v":{"message":{"author":{"role":"assistant"},"content":{"parts":[{"content_type":"image_asset_pointer","file_id":"file_generated001"}]}}}}`,
		`{"message":{"author":{"role":"tool"},"content":{"assetPointer":"sediment://att002"}}}`,
		`{"message":{"author":{"role":"assistant"},"content":{"text":"file_notgenerated"}}}`,
	} {
		var value any
		if err := json.Unmarshal([]byte(raw), &value); err != nil {
			t.Fatal(err)
		}
		collectOpenAIGeneratedImageRefs(value, &id, &ids)
	}
	if id != "conv" || !slices.Equal(ids, []string{"file_generated001", "sediment://att002"}) {
		t.Fatalf("%s: %v", id, ids)
	}
}

func TestWebBatchRecoversReadWithoutRedrawing(t *testing.T) {
	old := imagePollInterval
	imagePollInterval = time.Millisecond
	defer func() { imagePollInterval = old }()
	var polls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			t.Error("redrew batch")
		}
		if polls.Add(1) == 1 {
			w.WriteHeader(503)
			return
		}
		_, _ = io.WriteString(w, `{"mapping":{"a":{"message":{"author":{"role":"assistant"},"content":{"asset_pointer":"file_second02"}}}}}`)
	}))
	defer server.Close()
	a, _ := newTestAdapter(t, server)
	refs, err := a.image.pollImageBatch(t.Context(), wireAccount{Token: "AT"}, "conv", []string{"file_first001"}, 2)
	if err != nil || len(refs) != 2 || polls.Load() != 2 {
		t.Fatalf("refs=%v err=%v polls=%d", refs, err, polls.Load())
	}
}

func TestCodexQuotaRejectionUsesBodyReset(t *testing.T) {
	for _, tc := range []struct {
		body, header string
		exhausted    bool
		seconds      int
	}{
		{`{"error":{"type":"usage_limit_reached","resets_in_seconds":145}}`, "", true, 145},
		{`{"error":{"code":"usage_limit_reached","resets_in_seconds":145}}`, "35", true, 35},
		{`{"error":{"code":"rate_limit_exceeded","retry_after":20}}`, "", false, 20},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Retry-After", tc.header)
			w.WriteHeader(429)
			_, _ = io.WriteString(w, tc.body)
		}))
		a, _ := newTestAdapter(t, server)
		res, err := a.GenerateImage(t.Context(), provider.ImageGenerationRequest{Model: "codex-gpt-image-2", Prompt: "fox", Credential: testCredential(t, a, credentials{AccessToken: "AT"})})
		server.Close()
		if err != nil || res == nil || res.StatusCode != 429 || res.Header.Get("Retry-After") != strconv.Itoa(tc.seconds) || (res.RateLimit != nil && res.RateLimit.Scope == provider.RateLimitScopeQuota) != tc.exhausted {
			t.Fatalf("response=%+v err=%v", res, err)
		}
		res.Body.Close()
	}
}

func TestWebImageAliasFallsBackBeforeCreateOnly(t *testing.T) {
	var submits atomic.Int32
	base := imageUpstream(t, "", 0, &submits)
	var calls []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/backend-api/f/conversation/prepare" || r.URL.Path == "/backend-api/f/conversation" {
			var payload struct {
				Model string `json:"model"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Error(err)
			}
			calls = append(calls, payload.Model)
			if payload.Model == "gpt-6" {
				_, _ = io.WriteString(w, "{}")
				return
			}
		}
		base.Config.Handler.ServeHTTP(w, r)
	}))
	defer server.Close()
	a, _ := newTestAdapter(t, server)
	a.UpdateConfig(Config{})
	cred := testCredential(t, a, credentials{AccessToken: "AT"})
	a.rememberImageCatalog(cred.ID, map[string]bool{"gpt-6": true, "auto": true})
	res, err := a.GenerateImage(t.Context(), provider.ImageGenerationRequest{Model: "gpt-image-2.6-sunburst", Credential: cred, Prompt: "fox"})
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if submits.Load() != 1 || !slices.Equal(calls, []string{"gpt-6", "auto", "auto"}) {
		t.Fatalf("calls=%v submitted=%d", calls, submits.Load())
	}
	a.rememberImageCatalog(cred.ID, map[string]bool{"gpt-6": true, "auto": false})
	if a.retryImageModel(cred.ID, "gpt-image-2.6-sunburst", "gpt-6") != "gpt-6" {
		t.Fatal("selected a disabled model")
	}
}
