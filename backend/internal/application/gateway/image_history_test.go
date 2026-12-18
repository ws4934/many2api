package gateway

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	mediaapp "github.com/chenyme/grok2api/backend/internal/application/media"
	"github.com/chenyme/grok2api/backend/internal/domain/media"
	local "github.com/chenyme/grok2api/backend/internal/infra/media"
	"github.com/chenyme/grok2api/backend/internal/infra/persistence/relational"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
	"github.com/chenyme/grok2api/backend/internal/repository"
)

func historyFixture(t *testing.T, n int, adapter *singleImageAdapter) (fanOutFixture, *mediaapp.Service) {
	t.Helper()
	f := newFanOutFixture(t, n, adapter)
	jobs := relational.NewMediaJobRepository(f.database)
	store, err := local.NewLocalStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	assets := mediaapp.NewService(relational.NewMediaAssetRepository(f.database), jobs, store, nil, mediaapp.Config{MaxImageBytes: 1 << 20, MaxTotalBytes: 10 << 20})
	f.service.ConfigureMedia(jobs, 1)
	f.service.ConfigureMediaAssets(assets)
	return f, assets
}

func historyRow(t *testing.T, assets *mediaapp.Service, requestID string) media.Job {
	t.Helper()
	jobs, total, err := assets.AdminListJobs(t.Context(), 1, 20, requestID, repository.MediaJobListFilter{Kind: "image"}, repository.SortQuery{})
	if err != nil || total != 1 || len(jobs) != 1 {
		t.Fatalf("jobs=%+v total=%d err=%v", jobs, total, err)
	}
	j := jobs[0]
	if j.RequestID != requestID || j.Params.SyncImage == nil || j.CompletedAt == nil || j.CompletedAt.Before(j.CreatedAt) || j.UsagePending() || ImageJobResumable(j) || strings.HasPrefix(j.ID, ImageJobIDPrefix) {
		t.Fatalf("history=%+v", j)
	}
	return j
}

func TestSyncImageHistoryMultiAccountEdit(t *testing.T) {
	ctx := t.Context()
	adapter := &singleImageAdapter{delay: 50 * time.Millisecond}
	f, assets := historyFixture(t, 2, adapter)
	adapter.beforeReturn = func(ctx context.Context, _ *provider.Response) {
		media.ImageOutputsFrom(ctx).Archive(ctx, []byte("\x89PNG\r\n\x1a\nexample"))
	}
	res, err := f.service.EditImage(ctx, ImageInput{RequestID: "req-sync-edit", ClientKey: f.key, PublicModel: "img-fan-edit", Prompt: "winter", ImageURLs: []string{"data:image/png;base64,AAAA"}, Count: 2})
	if err != nil {
		t.Fatal(err)
	}
	if len(readFanned(t, res).Data) != 2 {
		t.Fatal("missing response data")
	}
	res.Finalize(Usage{}, "", "stream_interrupted")
	checkFannedAudits(t, f, "req-sync-edit", 2, 0)
	j := historyRow(t, assets, "req-sync-edit")
	out := j.Params.SyncImage
	if j.Operation != media.VideoOperationEdit || j.Status != media.StatusCompleted || j.Prompt != "winter" || !strings.Contains(j.AccountName, "fan-0") || !strings.Contains(j.AccountName, "fan-1") || len(out.AssetIDs) != 2 || out.Delivered != 2 || out.Requested != 2 {
		t.Fatalf("job=%+v out=%+v", j, out)
	}
	for _, id := range out.AssetIDs {
		asset, body, err := assets.OpenImage(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		body.Close()
		if asset.Origin.JobID != j.ID || asset.Origin.AccountID == 0 || asset.Origin.Operation != "image_edit" {
			t.Fatalf("origin=%+v", asset.Origin)
		}
	}
	if rows, err := f.service.mediaJobs.ListUnrecordedTerminalMediaJobs(ctx, 10); err != nil || len(rows) != 0 {
		t.Fatalf("billing replay: %v %v", rows, err)
	}
	if rows, err := f.service.mediaJobs.ListRecoverableMediaJobs(ctx, 10); err != nil || len(rows) != 0 {
		t.Fatalf("worker replay: %v %v", rows, err)
	}
	if _, err := assets.AdminDeleteImages(ctx, out.AssetIDs[:1]); err != nil {
		t.Fatal(err)
	}
	left := historyRow(t, assets, "req-sync-edit")
	if left.ResultMissing || len(left.Params.SyncImage.AssetIDs) != 1 || left.Params.SyncImage.Delivered != 2 {
		t.Fatal("sibling lost on cleanup")
	}
	if _, err := assets.AdminDeleteJobs(ctx, []string{j.ID}); err != nil {
		t.Fatal(err)
	}
	_, body, err := assets.OpenImage(ctx, out.AssetIDs[1])
	if err != nil {
		t.Fatal(err)
	}
	body.Close()
}

func TestSyncImageHistoryOutcomes(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		n, delivered, failed int
		status               media.Status
	}{
		{"failed", 1, 0, 1, media.StatusFailed}, {"partial", 2, 1, 1, media.StatusCompleted},
		{"closed", 1, 0, 1, media.StatusFailed}, {"success", 1, 1, 0, media.StatusCompleted},
	} {
		t.Run(tc.name, func(t *testing.T) {
			adapter := &singleImageAdapter{delay: 40 * time.Millisecond}
			f, assets := historyFixture(t, tc.n, adapter)
			if tc.name == "failed" || tc.name == "partial" {
				adapter.failFor = f.accounts[0]
			}
			res, err := f.service.GenerateImage(t.Context(), ImageInput{RequestID: "sync-req", ClientKey: f.key, PublicModel: "img-fan", Prompt: "fox", Count: tc.n})
			if tc.name == "failed" {
				if err == nil {
					t.Fatal("expected failure")
				}
			} else if err != nil {
				t.Fatal(err)
			} else if tc.name == "closed" {
				_ = res.Body.Close()
			} else {
				readFanned(t, res)
			}
			j := historyRow(t, assets, "sync-req")
			if j.Status != tc.status || j.Params.SyncImage.Delivered != tc.delivered || j.Params.SyncImage.Requested != tc.n || j.AccountName == "" || tc.failed > 0 && (j.ErrorCode == "" || j.ErrorMessage == "") {
				t.Fatalf("job=%+v result=%+v", j, j.Params.SyncImage)
			}
			checkFannedAudits(t, f, "sync-req", tc.delivered, tc.failed)
		})
	}
}

func TestInlineImageHistoryPreservesBody(t *testing.T) {
	raw := `{"metadata":{"b64_json":"eA=="},"data":[{"other":{"b64_json":"eA=="},"b64_json":"aGVsbG8="},{"b64_json":"\u0051Q=="},{"b64_json":"aW1hZ2U="}]}`
	var images []string
	body, counter, err := prefetchImageResult(io.NopCloser(strings.NewReader(raw)), func(b []byte) { images = append(images, string(b)) }, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	got, err := io.ReadAll(body)
	if err != nil || string(got) != raw || counter.outputCount() != 3 || strings.Join(images, ",") != "hello,A" {
		t.Fatalf("body=%s count=%d images=%v err=%v", got, counter.outputCount(), images, err)
	}
}

func TestSyncImageHistoryStream(t *testing.T) {
	adapter := &singleImageAdapter{}
	f, assets := historyFixture(t, 1, adapter)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	res, err := f.service.GenerateImage(ctx, ImageInput{RequestID: "stream-image", ClientKey: f.key, PublicModel: "img-fan", Prompt: "fox", Count: 1, Streaming: true})
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	res.Finalize(Usage{OutputImages: 1}, "", "stream_interrupted")
	res.Body.Close()
	j := historyRow(t, assets, "stream-image")
	if j.Status != media.StatusFailed || j.ErrorCode != "stream_interrupted" || j.Params.SyncImage.Delivered != 1 {
		t.Fatalf("stream history=%+v", j)
	}
}
