package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	accountapp "github.com/chenyme/grok2api/backend/internal/application/account"
	clientkeyapp "github.com/chenyme/grok2api/backend/internal/application/clientkey"
	pricingapp "github.com/chenyme/grok2api/backend/internal/application/pricing"
	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/domain/audit"
	"github.com/chenyme/grok2api/backend/internal/domain/clientkey"
	"github.com/chenyme/grok2api/backend/internal/domain/media"
	"github.com/chenyme/grok2api/backend/internal/domain/model"
	pricingdomain "github.com/chenyme/grok2api/backend/internal/domain/pricing"
	"github.com/chenyme/grok2api/backend/internal/domain/systemlog"
	"github.com/chenyme/grok2api/backend/internal/infra/observability"
	"github.com/chenyme/grok2api/backend/internal/infra/persistence/relational"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
	"github.com/chenyme/grok2api/backend/internal/infra/runtime/memory"
)

// checkpointVideoAdapter persists an upstream ID like Console and resumes
// from it instead of creating another job.
type checkpointVideoAdapter struct {
	diagnose        func(provider.VideoDiagnostics)
	observed        func(provider.VideoRequest)
	rejectedOutputs int
	mu              sync.Mutex
	calls           []string
	fail            error
	// submitted, when set, runs after the submission checkpoint is saved.
	submitted func()
	// seconds is the shortened duration the result reports.
	seconds int
}

func (a *checkpointVideoAdapter) Provider() account.Provider { return account.ProviderWeb }

func (a *checkpointVideoAdapter) Definition() provider.Definition {
	definition := testConversationDefinition(account.ProviderWeb)
	definition.Media.VideoGeneration = true
	return definition
}

func (a *checkpointVideoAdapter) GenerateVideo(ctx context.Context, request provider.VideoRequest) (provider.VideoResult, error) {
	if a.diagnose != nil {
		a.diagnose(provider.VideoDiagnosticsFrom(ctx))
	}
	if a.observed != nil {
		a.observed(request)
	}
	a.mu.Lock()
	a.calls = append(a.calls, fmt.Sprintf("%d:%s", request.Credential.ID, request.Checkpoint))
	a.mu.Unlock()
	if !strings.Contains(request.Checkpoint, "request_id") {
		if err := request.SaveCheckpoint(`{"submitting":true}`); err != nil {
			return provider.VideoResult{}, err
		}
		if a.submitted != nil {
			a.submitted()
		}
		if a.fail != nil {
			return provider.VideoResult{}, a.fail
		}
		if a.rejectedOutputs > 0 {
			a.rejectedOutputs--
			if err := request.SaveCheckpoint(""); err != nil {
				return provider.VideoResult{}, provider.WrapVideoStage(provider.VideoStageSubmitted, 0, err)
			}
			return provider.VideoResult{}, provider.WrapVideoStage(provider.VideoStageResultRejected, 502, checkpointRejectedResult{})
		}
		if err := request.SaveCheckpoint(`{"request_id":"created"}`); err != nil {
			return provider.VideoResult{}, err
		}
	}
	return provider.VideoResult{URL: "https://assets.example/video.mp4", ContentType: "video/mp4", AssetID: "video_asset_checkpoint", Seconds: a.seconds}, nil
}

type checkpointRejectedResult struct{}

func (checkpointRejectedResult) Error() string { return "视频生成结果异常" }
func (checkpointRejectedResult) UpstreamDiagnostic() (string, provider.DiagnosticResponse) {
	return "https://grok.com/rest/app-chat/conversations/new", provider.DiagnosticResponse{StatusCode: 200, Status: "OK", Body: []byte("视频生成结果异常")}
}

// videoJobFixture serves grok-imagine-video from two Web accounts through
// checkpointVideoAdapter; created jobs are pinned to the second account.
type videoJobFixture struct {
	service  *Service
	jobs     *relational.MediaJobRepository
	adapter  *checkpointVideoAdapter
	audits   *relational.AuditRepository
	prices   *pricingapp.Service
	key      clientkey.Key
	accounts []account.Credential
	route    model.Route
}

func newVideoJobFixture(t *testing.T) *videoJobFixture {
	t.Helper()
	ctx := context.Background()
	database, err := relational.OpenSQLite(ctx, filepath.Join(t.TempDir(), "video-job.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	if err := database.InitializeSchema(ctx); err != nil {
		t.Fatal(err)
	}
	accountRepo, modelRepo, auditRepo := relational.NewAccountRepository(database), relational.NewModelRepository(database), relational.NewAuditRepository(database)
	mediaRepo, keyRepo := relational.NewMediaJobRepository(database), relational.NewClientKeyRepository(database)
	key, err := keyRepo.Create(ctx, clientkey.Key{
		Name: "video-checkpoint", Prefix: "video-checkpoint", SecretHash: strings.Repeat("c", 64),
		EncryptedSecret: "encrypted", Enabled: true, RPMLimit: 60, MaxConcurrent: 4,
	})
	if err != nil {
		t.Fatal(err)
	}
	var accounts []account.Credential
	for index, priority := range []int{200, 100} {
		name := fmt.Sprintf("checkpoint-%d", index)
		credential, _, err := accountRepo.UpsertByIdentity(ctx, account.Credential{
			Provider: account.ProviderWeb, AuthType: account.AuthTypeSSO, WebTier: account.WebTierSuper,
			Name: name, SourceKey: name, EncryptedAccessToken: name + "-token", ExpiresAt: time.Now().Add(time.Hour),
			Enabled: true, AuthStatus: account.AuthStatusActive, Priority: priority, MaxConcurrent: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		accounts = append(accounts, credential)
	}
	if err := modelRepo.UpsertDiscovered(ctx, account.ProviderWeb, []string{"grok-imagine-video"}); err != nil {
		t.Fatal(err)
	}
	for _, credential := range accounts {
		if err := modelRepo.ReplaceAccountCapabilities(ctx, credential.ID, []string{"grok-imagine-video"}, time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
	}
	route, err := modelRepo.GetByProviderUpstream(ctx, account.ProviderWeb, "grok-imagine-video")
	if err != nil {
		t.Fatal(err)
	}
	adapter := &checkpointVideoAdapter{}
	registry := provider.NewRegistry(adapter)
	sticky := memory.NewStickyStore()
	accountService := accountapp.NewService(accountRepo, auditRepo, memory.NewDeviceSessionStore(), sticky, registry, testCipher(t), nil)
	selector := NewSelector(accountRepo, memory.NewConcurrencyLimiter(), sticky, registry, time.Hour, time.Second, time.Minute)
	service := NewService(modelRepo, auditRepo, accountService, clientkeyapp.NewService(keyRepo, nil, nil, 60, 4, nil), registry, selector, nil, 3)
	prices, err := pricingapp.NewService(ctx, relational.NewModelPriceRepository(database), func(account.Provider) bool { return true }, registry.PricingModel)
	if err != nil {
		t.Fatal(err)
	}
	service.SetPricing(prices)
	service.ConfigureMedia(mediaRepo, 1)
	return &videoJobFixture{service: service, jobs: mediaRepo, adapter: adapter, audits: auditRepo, prices: prices, key: key, accounts: accounts, route: route}
}

func (f *videoJobFixture) create(t *testing.T, id string) media.Job {
	t.Helper()
	now := time.Now().UTC()
	job := media.Job{
		ID: id, Kind: media.KindVideo, RequestID: "request-" + id, ClientKeyID: f.key.ID, ClientKeyName: f.key.Name,
		AccountID: f.accounts[1].ID, AccountName: f.accounts[1].Name, Provider: string(account.ProviderWeb),
		Model: f.route.PublicID, ModelRouteID: f.route.ID, UpstreamModel: f.route.UpstreamModel,
		Operation: media.VideoOperationGenerate, Prompt: "test", Seconds: 5, Quality: "720p",
		Status: media.StatusQueued, InputJSON: `{}`, CreatedAt: now, UpdatedAt: now,
	}
	if err := f.jobs.CreateMediaJob(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	return job
}

func (f *videoJobFixture) job(t *testing.T, id string) media.Job {
	t.Helper()
	stored, err := f.jobs.GetMediaJob(context.Background(), id, f.key.ID)
	if err != nil {
		t.Fatal(err)
	}
	return stored
}

func (f *videoJobFixture) videoAudit(t *testing.T, job media.Job) audit.Record {
	t.Helper()
	records, _, err := f.audits.List(context.Background(), 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	for _, record := range records {
		if record.RequestID == job.RequestID {
			full, err := f.audits.Get(context.Background(), record.ID)
			if err != nil {
				t.Fatal(err)
			}
			return full
		}
	}
	t.Fatal("video audit missing")
	return audit.Record{}
}

func (f *videoJobFixture) pricedJob(t *testing.T, id string) media.Job {
	t.Helper()
	if _, err := f.prices.Put(context.Background(), pricingapp.Input{Provider: string(account.ProviderWeb), PricingModel: "grok-imagine-video", Operation: string(pricingdomain.OperationVideo), Rates: map[pricingdomain.Component]string{pricingdomain.OutputSecond: "0.1"}}); err != nil {
		t.Fatal(err)
	}
	job := f.create(t, id)
	price, ok := f.prices.QuoteVideo(account.ProviderWeb, "grok-imagine-video", job.Quality, job.Seconds, 0)
	if !ok {
		t.Fatal("video price missing")
	}
	job.Price = &price
	if err := f.jobs.UpdateMediaJob(context.Background(), job); err != nil {
		t.Fatal(err)
	}
	return job
}

func TestVideoJobResumesCheckpointOnSubmittingAccountAndMarksUnknownSubmissionUncertain(t *testing.T) {
	ctx := context.Background()
	f := newVideoJobFixture(t)

	// A worker died after the upstream accepted the job: recovery resumes on
	// the submitting account from its checkpoint.
	resumed := f.create(t, "video_checkpoint_resume")
	now := time.Now().UTC()
	claimed, ok, err := f.jobs.TryClaimMediaJob(ctx, resumed.ID, now, now.Add(-time.Second), "claim_dead_video_worker")
	if err != nil || !ok {
		t.Fatalf("claim = %v %v", ok, err)
	}
	claimed.Checkpoint, claimed.Submitted = `{"request_id":"up-1"}`, true
	started := now.Add(-time.Minute)
	claimed.ProgressStartedAt = &started
	claimed.Progress = 50
	if err := f.jobs.UpdateMediaJob(ctx, claimed); err != nil {
		t.Fatal(err)
	}
	f.service.processMediaJob(ctx, resumed.ID)
	stored := f.job(t, resumed.ID)
	if want := fmt.Sprintf("%d:{\"request_id\":\"up-1\"}", f.accounts[1].ID); len(f.adapter.calls) != 1 || f.adapter.calls[0] != want {
		t.Fatalf("resume calls = %v, want %s", f.adapter.calls, want)
	}
	if stored.Status != media.StatusCompleted || stored.AccountID != f.accounts[1].ID || stored.Generation != 2 || stored.ProgressStartedAt == nil || !stored.ProgressStartedAt.Equal(started) {
		t.Fatalf("resumed job = %#v", stored)
	}

	// The create may have reached the upstream without returning an ID.
	f.adapter.calls, f.adapter.fail = nil, provider.WrapVideoStage(provider.VideoStageSubmitted, 0, errors.New("create response lost"))
	unknown := f.create(t, "video_checkpoint_unknown")
	f.service.processMediaJob(ctx, unknown.ID)
	stored = f.job(t, unknown.ID)
	if stored.Status != media.StatusUncertain || stored.ErrorCode != "submission_uncertain" || !stored.Submitted || len(f.adapter.calls) != 1 {
		t.Fatalf("unknown submission job = %#v calls = %v", stored, f.adapter.calls)
	}
}

// A running video job holds the short heartbeat lease, so recovery picks up
// a dead worker's job within minutes instead of hours.
func TestVideoJobHoldsTheHeartbeatLease(t *testing.T) {
	f := newVideoJobFixture(t)
	job := f.create(t, "video_lease")
	var lease time.Duration
	f.adapter.submitted = func() { lease = time.Until(*f.job(t, job.ID).LeaseUntil) }
	f.service.processMediaJob(context.Background(), job.ID)
	if lease <= 0 || lease > mediaJobLease {
		t.Fatalf("lease while running = %v, want at most %v", lease, mediaJobLease)
	}
}

// A job whose workers keep dying ends instead of being reclaimed forever.
func TestVideoJobEndsAfterTooManyClaims(t *testing.T) {
	ctx := context.Background()
	f := newVideoJobFixture(t)
	job := f.create(t, "video_claims")
	for i := range mediaJobMaxClaims {
		now := time.Now().UTC()
		if _, ok, err := f.jobs.TryClaimMediaJob(ctx, job.ID, now, now.Add(-time.Second), fmt.Sprintf("claim_dead_worker_%d", i)); err != nil || !ok {
			t.Fatalf("claim %d = %v %v", i, ok, err)
		}
	}
	f.service.processMediaJob(ctx, job.ID)
	if stored := f.job(t, job.ID); stored.Status != media.StatusFailed || stored.ErrorCode != "recovery_exhausted" || len(f.adapter.calls) != 0 {
		t.Fatalf("job = %#v calls = %v", stored, f.adapter.calls)
	}
}

// A provider that generates a shorter video than requested (the Web free-tier
// cap) gets the job recorded and billed at the delivered duration.
func TestShortenedVideoIsBilledAtItsDuration(t *testing.T) {
	f := newVideoJobFixture(t)
	if _, err := f.prices.Put(context.Background(), pricingapp.Input{Provider: string(account.ProviderWeb), PricingModel: "grok-imagine-video", Operation: string(pricingdomain.OperationVideo),
		Rates: map[pricingdomain.Component]string{pricingdomain.OutputSecond: "0.1"}}); err != nil {
		t.Fatal(err)
	}
	job := f.create(t, "video_shortened")
	f.adapter.seconds = 3
	f.service.processMediaJob(context.Background(), job.ID)
	want, ok := f.prices.QuoteVideo(account.ProviderWeb, "grok-imagine-video", job.Quality, 3, 0)
	stored := f.job(t, job.ID)
	if !ok || stored.Status != media.StatusCompleted || stored.Seconds != 3 || stored.Price == nil || stored.Price.CostInUSDTicks != want.CostInUSDTicks {
		t.Fatalf("job = %s %ds price %+v, want completed 3s at %+v (priced %t)", stored.Status, stored.Seconds, stored.Price, want, ok)
	}
}

func TestRejectedVideoOutputSwitchesAccountInSameJob(t *testing.T) {
	f := newVideoJobFixture(t)
	f.adapter.rejectedOutputs = 1
	f.service.UpdateVideoMaxAttempts(3)
	job := f.pricedJob(t, "video_rejected_result_failover")
	var starts []time.Time
	f.adapter.observed = func(request provider.VideoRequest) {
		current := f.job(t, job.ID)
		if current.Progress != 1 || current.ProgressStartedAt == nil || current.DisplayProgress(time.Now()) > 2 {
			t.Fatalf("fresh attempt retained progress: %+v", current)
		}
		starts = append(starts, *current.ProgressStartedAt)
		request.Progress(100) // Even a rejected completed stream must not leak into the next attempt.
	}
	f.service.processMediaJob(context.Background(), job.ID)
	stored := f.job(t, job.ID)
	if stored.Status != media.StatusCompleted || stored.AccountID != f.accounts[0].ID || stored.ErrorCode != "" || len(f.adapter.calls) != 2 {
		t.Fatalf("job=%+v calls=%v", stored, f.adapter.calls)
	}
	if len(starts) != 2 || !starts[1].After(starts[0]) {
		t.Fatalf("attempt anchors = %v", starts)
	}
	first := strings.SplitN(f.adapter.calls[0], ":", 2)
	second := strings.SplitN(f.adapter.calls[1], ":", 2)
	if first[0] == second[0] || strings.Contains(second[1], "submitting") {
		t.Fatalf("calls=%v", f.adapter.calls)
	}
	record := f.videoAudit(t, job)
	if record.StatusCode != http.StatusOK || record.MediaOutputSeconds != int64(job.Seconds) || record.CostInUSDTicks+record.EstimatedCostInUSDTicks != job.Price.CostInUSDTicks || len(record.Attempts) != 1 || record.Attempts[0].Stage != "video_result_rejected" || record.Attempts[0].UpstreamStatusCode == nil || *record.Attempts[0].UpstreamStatusCode != http.StatusOK {
		t.Fatalf("failover audit=%+v", record)
	}
}
func TestRepeatedRejectedVideoOutputExhaustsCandidatesWithoutDelivery(t *testing.T) {
	f := newVideoJobFixture(t)
	f.adapter.rejectedOutputs = 10
	f.service.UpdateVideoMaxAttempts(3)
	job := f.pricedJob(t, "video_rejected_result_exhausted")
	f.service.processMediaJob(context.Background(), job.ID)
	stored := f.job(t, job.ID)
	if stored.Status != media.StatusFailed || stored.ErrorCode != "video_result_invalid" || stored.UpstreamURL != "" || stored.ResultAssetID != "" || stored.Submitted || len(f.adapter.calls) != 2 || stored.UsagePending() {
		t.Fatalf("job=%+v calls=%v", stored, f.adapter.calls)
	}
	record := f.videoAudit(t, job)
	if record.StatusCode != http.StatusBadGateway || record.CostInUSDTicks != 0 || record.EstimatedCostInUSDTicks != 0 || record.MediaOutputSeconds != 0 || len(record.Attempts) != 2 {
		t.Fatalf("rejected result billed or marked successful: %+v", record)
	}
}

func TestRejectedVideoOutputHonorsAttemptBudget(t *testing.T) {
	f := newVideoJobFixture(t)
	f.adapter.rejectedOutputs = 10
	f.service.UpdateVideoMaxAttempts(1)
	job := f.create(t, "video_rejected_result_budget")
	f.service.processMediaJob(context.Background(), job.ID)
	if stored := f.job(t, job.ID); stored.Status != media.StatusFailed || stored.ErrorCode != "video_result_invalid" || len(f.adapter.calls) != 1 {
		t.Fatalf("job=%+v calls=%v", stored, f.adapter.calls)
	}
}

func TestVideoRecoveryUsesSnapshotAfterCatalogRemoval(t *testing.T) {
	f := newVideoJobFixture(t)
	ctx := t.Context()
	job := f.create(t, "video_resume_catalog")
	job.Submitted = true
	job.Checkpoint = `{"request_id":"original"}`
	job.UpstreamModel = model.DisplayUpstreamModel(f.route.Provider, f.route.UpstreamModel)
	if err := f.jobs.UpdateMediaJob(ctx, job); err != nil {
		t.Fatal(err)
	}
	if err := f.service.models.(*relational.ModelRepository).Delete(ctx, job.ModelRouteID); err != nil {
		t.Fatal(err)
	}
	f.adapter.observed = func(req provider.VideoRequest) {
		if req.Credential.ID != job.AccountID || req.Model != f.route.UpstreamModel || req.Checkpoint != job.Checkpoint {
			t.Fatalf("unexpected recovery: %s %s %d", req.Model, req.Checkpoint, req.Credential.ID)
		}
	}
	f.service.processMediaJob(ctx, job.ID)
	if got := f.job(t, job.ID); got.Status != media.StatusCompleted || len(f.adapter.calls) != 1 {
		t.Fatalf("status=%s calls=%v", got.Status, f.adapter.calls)
	}
}

func TestLongerVideoDoesNotExceedReservedQuote(t *testing.T) {
	f := newVideoJobFixture(t)
	job := f.pricedJob(t, "video_longer")
	f.adapter.seconds = 15
	f.service.processMediaJob(t.Context(), job.ID)
	stored := f.job(t, job.ID)
	audit := f.videoAudit(t, job)
	if stored.Status != media.StatusCompleted || stored.Seconds != 15 || audit.MediaOutputSeconds != 15 || stored.Price.CostInUSDTicks != job.Price.CostInUSDTicks || audit.CostInUSDTicks+audit.EstimatedCostInUSDTicks != job.Price.CostInUSDTicks {
		t.Fatalf("actual=%ds audit=%ds price=%+v want=%+v", stored.Seconds, audit.MediaOutputSeconds, stored.Price, job.Price)
	}
}

type retryDeliveryAdapter struct {
	*checkpointVideoAdapter
	downloads int
	firstErr  error
}

func (a *retryDeliveryAdapter) GenerateVideo(ctx context.Context, req provider.VideoRequest) (provider.VideoResult, error) {
	result, err := a.checkpointVideoAdapter.GenerateVideo(ctx, req)
	result.AssetID = ""
	return result, err
}
func (a *retryDeliveryAdapter) DownloadVideo(_ context.Context, c account.Credential, raw string) (io.ReadCloser, string, int64, error) {
	a.downloads++
	if a.firstErr != nil {
		return nil, "", 0, a.firstErr
	}
	return io.NopCloser(strings.NewReader("video")), "video/mp4", 5, nil
}

type retryDeliveryStore struct{ videoAssetStoreStub }

func (s *retryDeliveryStore) SaveVideo(ctx context.Context, id, contentType string, body io.Reader) (media.Asset, error) {
	data, err := io.ReadAll(body)
	if err != nil {
		return media.Asset{}, err
	}
	return media.Asset{ID: "vid_retry_delivery_000001", SizeBytes: int64(len(data)), MIMEType: contentType}, nil
}

func TestVideoRetryOnlyDownloadsAndSettlesOnce(t *testing.T) {
	ctx := t.Context()
	f := newVideoJobFixture(t)
	a := &retryDeliveryAdapter{checkpointVideoAdapter: f.adapter, firstErr: context.Canceled}
	f.service.providers = provider.NewRegistry(a)
	f.service.ConfigureMediaAssets(&retryDeliveryStore{})
	job := f.pricedJob(t, "video_delivery_resume")
	f.service.processMediaJob(ctx, job.ID)
	failed := f.job(t, job.ID)
	if !failed.CanRetryDownload() || failed.DownloadAttempt != 1 || failed.UpstreamURL == "" || failed.Phase != "downloading" {
		t.Fatalf("failed job: %+v", failed)
	}
	a.firstErr = nil
	resumed, err := f.service.RetryMediaJob(ctx, job.ID, "")
	if err != nil || resumed.ID != job.ID {
		t.Fatal("resume", err)
	}
	f.service.processMediaJob(ctx, job.ID)
	done := f.job(t, job.ID)
	if len(a.calls) != 1 || a.downloads != 2 || done.Status != media.StatusCompleted || done.AccountID != failed.AccountID || done.DownloadBytes != 5 || done.DownloadTotal != 5 || done.DownloadAttempt != 2 || done.UsagePending() {
		t.Fatalf("creates=%d downloads=%d result=%+v", len(a.calls), a.downloads, done)
	}
	if _, err = f.service.RetryMediaJob(ctx, job.ID, ""); !errors.Is(err, ErrMediaJobNotRetryable) {
		t.Fatal("repeated completion", err)
	}
	rows, _, err := f.audits.List(ctx, 0, 20)
	if err != nil || len(rows) != 2 {
		t.Fatal("audits", len(rows), err)
	}
	var charged int64
	for _, row := range rows {
		charged += row.CostInUSDTicks + row.EstimatedCostInUSDTicks
	}
	if charged != job.Price.CostInUSDTicks {
		t.Fatal(charged, job.Price.CostInUSDTicks)
	}
}

func TestVideoPermanentDownloadFailureIsNotRetried(t *testing.T) {
	adapter := &retryDeliveryAdapter{firstErr: provider.ErrInvalidVideoSource}
	service := &Service{mediaAssets: &retryDeliveryStore{}}
	_, err := service.persistRemoteVideo(t.Context(), &media.Job{ID: "test"}, adapter, account.Credential{}, provider.VideoResult{URL: "https://example.test/no"})
	if !errors.Is(err, provider.ErrInvalidVideoSource) || adapter.downloads != 1 {
		t.Fatal(err, adapter.downloads)
	}
}

type unavailableJobRepo struct{ videoUsageRepository }

func (*unavailableJobRepo) GetMediaJob(context.Context, string, uint64) (media.Job, error) {
	return media.Job{}, context.DeadlineExceeded
}
func TestVideoLookupPreservesTransientError(t *testing.T) {
	s := &Service{mediaJobs: &unavailableJobRepo{}}
	if _, err := s.GetVideo(t.Context(), "vid", clientkey.Key{ID: 1}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
}

type rotatingVideoLink struct {
	videoPersistAdapter
	refresh int
}

func (a *rotatingVideoLink) DownloadVideo(ctx context.Context, c account.Credential, raw string) (io.ReadCloser, string, int64, error) {
	if raw == "https://cdn.example/old" {
		a.downloadCalls++
		_, err := provider.VideoDownloadHeaders(&http.Response{StatusCode: 403})
		return nil, "", 0, err
	}
	return a.videoPersistAdapter.DownloadVideo(ctx, c, raw)
}
func (a *rotatingVideoLink) RefreshVideoURL(_ context.Context, c account.Credential, checkpoint string) (string, error) {
	a.refresh++
	if checkpoint != `{"request_id":"original"}` || c.ID != 12 {
		return "", errors.New("wrong checkpoint")
	}
	return "https://cdn.example/fresh", nil
}

func TestRefreshSignedVideoLinkWithoutCreating(t *testing.T) {
	a := &rotatingVideoLink{}
	s := Service{mediaAssets: &videoAssetStoreStub{}}
	job := media.Job{ID: "video_job", Checkpoint: `{"request_id":"original"}`}
	r, err := s.persistRemoteVideo(t.Context(), &job, a, account.Credential{ID: 12}, provider.VideoResult{URL: "https://cdn.example/old"})
	if err != nil || a.refresh != 1 || a.downloadCalls != 2 || a.generateCalls != 0 || r.URL != "https://cdn.example/fresh" || job.UpstreamURL != r.URL {
		t.Fatal(r, err, a)
	}
}

type videoLogSink struct{ entries []systemlog.Entry }

func (s *videoLogSink) Enqueue(entry systemlog.Entry) {
	if entry.Message == "video_upstream_error" {
		s.entries = append(s.entries, entry)
	}
}

func TestVideoRecoveredDiagnosticsReachAuditAndLogs(t *testing.T) {
	f := newVideoJobFixture(t)
	job := f.create(t, "video_diagnostics")
	sink := &videoLogSink{}
	var output bytes.Buffer
	f.service.SetLogger(observability.WithSystemLogs(slog.New(slog.NewJSONHandler(&output, nil)), sink, "test"))
	detail := strings.Repeat("渲染失败", 900) + " trace-end"
	f.adapter.diagnose = func(record provider.VideoDiagnostics) {
		if record == nil {
			t.Fatal("no diagnostics attached")
		}
		record("video_submit", "POST", "/chat/stream?session_id=private-demo", provider.DiagnosticResponse{
			StatusCode: 502, Header: http.Header{"X-Request-Id": {"trace-001"}, "Set-Cookie": {"private-demo"}},
			Body: []byte(`{"error":{"message":"` + detail + `","url":"https://cdn.test/a?sig=private-demo","token":"private-demo","data_base64":"private-demo","session_id":"private-demo"}}`),
		})
	}
	f.service.processMediaJob(t.Context(), job.ID)
	record := f.videoAudit(t, job)
	if record.StatusCode != 200 || len(record.Attempts) != 1 || len(sink.entries) != 1 {
		t.Fatalf("status %d attempts %d logs %d", record.StatusCode, len(record.Attempts), len(sink.entries))
	}
	a := record.Attempts[0]
	if a.Stage != "video_submit" || a.Method != "POST" || a.RequestPath != "/chat/stream" || a.UpstreamStatusCode == nil || *a.UpstreamStatusCode != 502 || a.ResponseBodyTruncated {
		t.Fatalf("wrong audit stage=%s path=%s", a.Stage, a.RequestPath)
	}
	entry := sink.entries[0]
	if entry.RequestID != job.RequestID || entry.Fields["job_id"] != job.ID || entry.Fields["upstream_body"] != string(a.ResponseBody) {
		t.Fatal("system log lost upstream details")
	}
	for _, v := range []any{a, entry} {
		data, err := json.Marshal(v)
		if err != nil || bytes.Contains(data, []byte("private-demo")) || !bytes.Contains(data, []byte("trace-001")) {
			t.Fatalf("unsafe or incomplete %T", v)
		}
	}
	if !bytes.Contains(a.ResponseBody, []byte(detail)) || !strings.Contains(output.String(), detail) || strings.Contains(output.String(), "private-demo") {
		t.Fatal("body lost details or leaked secrets")
	}
}

func TestVideoDiagnosticLogPartsPreserveLargeResponse(t *testing.T) {
	sink := &videoLogSink{}
	service := &Service{logger: observability.WithSystemLogs(slog.New(slog.DiscardHandler), sink, "test")}
	attempts := newFailureAttemptRecorder("POST", "/videos")
	record := service.videoDiagnostics(attempts, media.Origin{JobID: "large"})
	text := strings.Repeat("中", diagnosticBodyLimit/3-5) + "\nauth_token=private-test\n过界\nlast line"
	record("video_submit", "POST", "/chat/stream", provider.DiagnosticResponse{StatusCode: 502, Body: []byte(text)})
	if len(sink.entries) != 2 || len(attempts.attempts) != 1 || !attempts.attempts[0].ResponseBodyTruncated {
		t.Fatalf("entries=%d attempts=%d", len(sink.entries), len(attempts.attempts))
	}
	var all strings.Builder
	for i, entry := range sink.entries {
		if fmt.Sprint(entry.Fields["body_part"]) != fmt.Sprint(i+1) || entry.Fields["body_more"] != (i == 0) || entry.Fields["body_truncated"] != false {
			t.Fatal("missing part sequence or incorrect truncation flag")
		}
		all.WriteString(entry.Fields["upstream_body"].(string))
	}
	if all.String() != strings.Replace(text, "private-test", "[REDACTED]", 1) {
		t.Fatal("log part boundary corrupted the response")
	}
}
