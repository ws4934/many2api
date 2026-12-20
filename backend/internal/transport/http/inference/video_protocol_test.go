package inference

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"mime/multipart"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	accountapp "github.com/chenyme/grok2api/backend/internal/application/account"
	clientkeyapp "github.com/chenyme/grok2api/backend/internal/application/clientkey"
	"github.com/chenyme/grok2api/backend/internal/application/gateway"
	mediaapp "github.com/chenyme/grok2api/backend/internal/application/media"
	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/domain/clientkey"
	"github.com/chenyme/grok2api/backend/internal/domain/media"
	localmedia "github.com/chenyme/grok2api/backend/internal/infra/media"
	"github.com/chenyme/grok2api/backend/internal/infra/persistence/relational"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
	"github.com/chenyme/grok2api/backend/internal/infra/provider/muse"
	"github.com/chenyme/grok2api/backend/internal/infra/runtime/memory"
	"github.com/chenyme/grok2api/backend/internal/transport/http/middleware"
	"github.com/gin-gonic/gin"
)

// Real HTTP, route selection, durable queue and polling. No workers run here.
func TestVideoProtocolRoundTrip(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := t.Context()
	db, err := relational.OpenSQLite(ctx, filepath.Join(t.TempDir(), "protocol.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.InitializeSchema(ctx); err != nil {
		t.Fatal(err)
	}
	accounts, models, audits, keys := relational.NewAccountRepository(db), relational.NewModelRepository(db), relational.NewAuditRepository(db), relational.NewClientKeyRepository(db)
	if _, _, err := accounts.UpsertByIdentity(ctx, account.Credential{Provider: account.ProviderMuse, AuthType: account.AuthTypeOAuth, Name: "mock", SourceKey: "mock", EncryptedAccessToken: "mock", Enabled: true, AuthStatus: account.AuthStatusActive, MaxConcurrent: 2}); err != nil {
		t.Fatal(err)
	}
	if err := models.ReplaceProviderRoutes(ctx, account.ProviderMuse, muse.Routes()); err != nil {
		t.Fatal(err)
	}
	key, err := keys.Create(ctx, clientkey.Key{Name: "test", Prefix: "muse-test", SecretHash: strings.Repeat("a", 64), EncryptedSecret: "test", Enabled: true, RPMLimit: 60, MaxConcurrent: 4, ProviderScope: clientkey.AllProviders()})
	if err != nil {
		t.Fatal(err)
	}
	registry := provider.NewRegistry(muse.NewAdapter(muse.Config{}, nil, nil, nil, nil))
	sticky := memory.NewStickyStore()
	accountService := accountapp.NewService(accounts, audits, memory.NewDeviceSessionStore(), sticky, registry, nil, nil)
	selector := gateway.NewSelector(accounts, memory.NewConcurrencyLimiter(), sticky, registry, time.Hour, time.Second, time.Minute)
	service := gateway.NewService(models, audits, accountService, clientkeyapp.NewService(keys, nil, nil, 60, 4, nil), registry, selector, nil, 1)
	jobs := relational.NewMediaJobRepository(db)
	service.ConfigureMedia(jobs, 1)
	objects, err := localmedia.NewLocalStore(filepath.Join(t.TempDir(), "video-inputs"))
	if err != nil {
		t.Fatal(err)
	}
	assets := mediaapp.NewService(relational.NewMediaAssetRepository(db), jobs, objects, nil, mediaapp.Config{MaxImageBytes: 20 << 20, MaxTotalBytes: 1 << 30, CleanupThresholdPercent: 90, CleanupInterval: time.Hour})
	service.ConfigureMediaAssets(assets)
	router := gin.New()
	NewHandler(service, nil, 2<<20).Register(router.Group("/v1", func(c *gin.Context) { c.Set(middleware.ClientKey, key); c.Set(middleware.RequestIDKey, "test-video") }))
	call := func(method, path, body, contentType, idem string, status int) map[string]any {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", contentType)
		if idem != "" {
			req.Header.Set("Idempotency-Key", idem)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		var out map[string]any
		if rec.Code != status || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
			t.Fatalf("%s status=%d body=%s", path, rec.Code, rec.Body.String())
		}
		return out
	}
	const body = `{"model":"muse-video-2.0","prompt":"rain","seconds":"20","size":"1280x720","image_url":"https://example.test/frame.png"}`
	created := call("POST", "/v1/videos", body, "application/json", "idem", 200)
	id, _ := created["id"].(string)
	if id == "" || created["request_id"] != id || created["task_id"] != id || created["status"] != "queued" || created["size"] != "1280x720" || created["seconds"] != "20" {
		t.Fatalf("created %+v", created)
	}
	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	for k, v := range map[string]string{"model": "muse-video-2.0", "prompt": "rain", "duration": "20", "size": "1280x720", "input_reference": "https://example.test/frame.png"} {
		if err := w.WriteField(k, v); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if duplicate := call("POST", "/v1/videos", b.String(), w.FormDataContentType(), "idem", 200); duplicate["id"] != id {
		t.Fatal(duplicate)
	}
	call("POST", "/v1/videos", strings.Replace(body, "rain", "fog", 1), "application/json", "idem", 409)
	call("POST", "/v1/videos", body, "application/json", strings.Repeat("a", 161), 400)
	now := time.Now().UTC()
	job, ok, err := jobs.TryClaimMediaJob(ctx, id, now, now.Add(time.Minute), "video_protocol_worker")
	if err != nil || !ok || job.Params.VideoProtocol != videoOpenAI || job.Params.VideoPath != "/v1/videos" {
		t.Fatalf("claim: %+v %v", job, err)
	}
	poll := func(path, want string) map[string]any {
		t.Helper()
		result := call("GET", path, "", "", "", 200)
		if result["status"] != want {
			t.Fatalf("%s: %+v", path, result)
		}
		return result
	}
	poll("/v1/videos/"+id, "in_progress")
	call("GET", "/v1/videos/"+id+"/content", "", "", "", 409)
	poll("/v1/videos/generations/"+id, "processing")
	poll("/v1/videos/"+id+"?protocol=xai", "pending")
	job.Status, job.Seconds, job.CompletedAt, job.UpstreamURL = media.StatusCompleted, 15, &now, "https://private.example/video?secret=hidden"
	if err := jobs.UpdateMediaJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	done := poll("/v1/videos/"+id, "completed")
	if done["url"] != "/v1/videos/"+id+"/content" || done["seconds"] != "15" || done["progress"] != float64(100) {
		t.Fatal(done)
	}
	if again := call("POST", "/v1/videos", body, "application/json", "idem", 200); again["status"] != "completed" || again["id"] != id {
		t.Fatal(again)
	}
	legacy := call("POST", "/v1/videos/generations", body, "application/json", "legacy", 200)
	poll("/v1/videos/"+legacy["request_id"].(string), "pending")
	if len(legacy) != 1 {
		t.Fatalf("xAI creation response changed: %v", legacy)
	}
	museJob := call("POST", "/v1/videos?protocol=muse", body, "application/json", "muse", 200)
	if museJob["object"] != "video.task" || museJob["task_id"] != museJob["id"] {
		t.Fatal(museJob)
	}
	poll("/v1/videos/"+museJob["id"].(string), "queued")
	const withFile = `{"model":"muse-video-2.0","prompt":"rain","files":[{"filename":"brief.txt","file_url":"https://example.test/brief.txt","requires_file_ref":true}]}`
	queued := call("POST", "/v1/videos", withFile, "application/json", "files", 200)
	fileJob, claimed, err := jobs.TryClaimMediaJob(ctx, queued["id"].(string), now, now.Add(time.Minute), "video_file_worker")
	var inputs struct{ Files []provider.ReferenceFile }
	if err != nil || !claimed || json.Unmarshal([]byte(fileJob.InputJSON), &inputs) != nil || len(inputs.Files) != 1 || !inputs.Files[0].RequiresFileRef || inputs.Files[0].URL != "https://example.test/brief.txt" {
		t.Fatalf("lost queued file: %s, %v", fileJob.InputJSON, err)
	}
	call("POST", "/v1/videos", strings.Replace(withFile, "brief.txt", "new.txt", 1), "application/json", "files", 409)
	call("POST", "/v1/videos", strings.Replace(withFile, "file_url", "file_data", 1), "application/json", "", 400)
	call("POST", "/v1/videos", strings.Replace(withFile, "https://", "http://", 1), "application/json", "", 400)
	job.UpstreamURL = ""
	if err := jobs.UpdateMediaJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	call("GET", "/v1/videos/"+id+"/content", "", "", "", 410)
	// A completed job remains idempotent after staging cleanup, even if
	// the catalog no longer admits new jobs for that public name.
	raw, err := base64.StdEncoding.DecodeString(onePixelPNG)
	if err != nil {
		t.Fatal(err)
	}
	asset, err := assets.SaveInputImage(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	stagedBody := `{"model":"muse-video-2.0","input_reference":{"file_id":"` + asset.ID + `"}}`
	staged := call("POST", "/v1/videos", stagedBody, "application/json", "staged", 200)
	stored, err := jobs.GetMediaJob(ctx, staged["id"].(string), key.ID)
	if err != nil {
		t.Fatal(err)
	}
	stored.Status, stored.CompletedAt = media.StatusCompleted, &now
	if err := jobs.UpdateMediaJob(ctx, stored); err != nil {
		t.Fatal(err)
	}
	if err := assets.ReleaseInputAssets(ctx, []string{media.InputReference(asset.ID)}); err != nil {
		t.Fatal(err)
	}
	if err := models.Delete(ctx, stored.ModelRouteID); err != nil {
		t.Fatal(err)
	}
	if retry := call("POST", "/v1/videos", stagedBody, "application/json", "staged", 200); retry["id"] != staged["id"] {
		t.Fatal(retry)
	}
	key.ID++
	call("GET", "/v1/videos/"+id, "", "", "", 404)
	call("GET", "/v1/videos/generations/"+id, "", "", "", 404)
}

func TestVideoMultipartAndReferenceGrammar(t *testing.T) {
	var b bytes.Buffer
	w := multipart.NewWriter(&b)
	raw, err := base64.StdEncoding.DecodeString(onePixelPNG)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"input_reference", "reference_images[]"} {
		if k != "input_reference" {
			if err := w.WriteField(k, "https://example.test/first.png"); err != nil {
				t.Fatal(err)
			}
		}
		file, err := w.CreateFormFile(k, "frame.png")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := file.Write(raw); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.WriteField("generate_audio", "false"); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	var r videoGenerationRequest
	if err := readVideoParts(multipart.NewReader(&b, w.Boundary()), &r); err != nil {
		t.Fatal(err)
	}
	r = r.adapted()
	if r.Image == nil || r.Image.URL != onePixelDataURI || r.GenerateAudio == nil || *r.GenerateAudio || len(r.ReferenceImages) != 2 || r.ReferenceImages[0].URL != "https://example.test/first.png" || r.ReferenceImages[1].URL != onePixelDataURI {
		t.Fatalf("%+v", r)
	}
	for _, field := range []string{"image_url", "reference_image", "input_reference", "image"} {
		var v videoGenerationRequest
		if err := json.Unmarshal([]byte(`{"`+field+`":{"image_url":{"b64_json":"`+onePixelPNG+`"}}}`), &v); err != nil {
			t.Fatal(err)
		}
		if uri, err := normalizeVideoReference(v.adapted().Image.URL, false); err != nil || uri != onePixelDataURI {
			t.Fatalf("%s %q %v", field, uri, err)
		}
	}
}

func TestVideoFailureDialects(t *testing.T) {
	for _, tc := range []struct {
		status       media.Status
		code, reason string
	}{
		{media.StatusFailed, "rate_limited", "rate_limited"}, {media.StatusUncertain, "recovery_exhausted", "submission_uncertain"}, {media.StatusCanceled, "", "canceled"},
	} {
		job := media.Job{Status: tc.status, ErrorCode: tc.code}
		xai := videoGenerationResponse(job)
		compat := compatibleVideoResponse(job, videoOpenAI, "")
		if xai["status"] != "failed" || xai["error"].(gin.H)["reason"] != tc.reason || compat["error"].(gin.H)["code"] != tc.reason || compat["url"] != nil {
			t.Fatalf("%v %v", xai, compat)
		}
	}
	expired := compatibleVideoResponse(media.Job{Status: media.StatusCompleted}, videoMuse, "/gone")
	if expired["status"] != "failed" || expired["url"] != nil {
		t.Fatal(expired)
	}
}

func TestVideoMultipartValidation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	NewHandler(nil, nil, 4096).Register(router.Group("/v1"))
	png, err := base64.StdEncoding.DecodeString(onePixelPNG)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, field string
		data        []byte
		status      int
	}{
		{"uploaded frame", "input_reference", png, 401},
		{"wrong media", "reference_videos", png, 400},
		{"invalid frame", "image", []byte("not a PNG"), 400},
		{"oversize", "image", make([]byte, 5000), 413},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var b bytes.Buffer
			w := multipart.NewWriter(&b)
			if err := w.WriteField("model", "muse-video"); err != nil {
				t.Fatal(err)
			}
			if err := w.WriteField("prompt", "test"); err != nil {
				t.Fatal(err)
			}
			part, err := w.CreateFormFile(tc.field, "file")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := part.Write(tc.data); err != nil {
				t.Fatal(err)
			}
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			req := httptest.NewRequest("POST", "/v1/videos", &b)
			req.Header.Set("Content-Type", w.FormDataContentType())
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != tc.status {
				t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestRemovedVideoDoesNotAdvertiseDeadLink(t *testing.T) {
	job := media.Job{ID: "video_missing", Status: media.StatusCompleted}
	for _, payload := range []map[string]any{videoGenerationResponse(job, "/dead"), compatibleVideoResponse(job, videoOpenAI, "/dead"), compatibleVideoResponse(job, videoMuse, "/dead")} {
		if payload["status"] != "failed" || payload["video_url"] != nil || payload["error"] == nil {
			t.Fatal(payload)
		}
	}
}

func TestImageReferenceFiles(t *testing.T) {
	for _, edit := range []bool{false, true} {
		var req imageRequest
		if err := json.Unmarshal([]byte(`{"model":"muse-image","prompt":"draw","files":[{"filename":"note.txt","file_data":"YQ=="},{"file_url":"https://example.test/doc","requires_file_ref":true}]}`), &req); err != nil {
			t.Fatal(err)
		}
		if edit {
			req.Image = imageSources{"https://example.test/input.png"}
		}
		got, problem := req.input(edit)
		if problem != "" || len(got.Files) != 2 || got.Files[0].Data != "YQ==" || !got.Files[1].RequiresFileRef {
			t.Fatalf("files=%+v problem=%s", got.Files, problem)
		}
		req.Files[0].URL = "https://example.test/other"
		if _, problem = req.input(edit); problem == "" {
			t.Fatal("ambiguous file accepted")
		}
	}
}
