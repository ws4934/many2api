package gateway

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	mediaapp "github.com/chenyme/grok2api/backend/internal/application/media"
	"github.com/chenyme/grok2api/backend/internal/domain/media"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
)

type webProfileFixture struct {
	*asyncImageAdapter
	invalid  uint64
	mismatch bool
	calls    []uint64
}

func (a *webProfileFixture) GenerateImage(ctx context.Context, r provider.ImageGenerationRequest) (*provider.Response, error) {
	a.calls = append(a.calls, r.Credential.ID)
	if r.Credential.ID == a.invalid && r.Model == "gpt-image-2" {
		if a.mismatch {
			if r.Background == "transparent" {
				if rejected := media.ImageOutputsFrom(ctx).Rejected; rejected != nil {
					rejected(ctx, a.image)
				}
				return nil, provider.NewMediaPostProcessingError(provider.MediaPostProcessingValidation, provider.ErrImageBackgroundMismatch)
			}
		} else {
			return nil, &provider.ImageStageError{Stage: "prepare", Cause: provider.ErrImagePrepareUnavailable}
		}
	}
	return &provider.Response{Header: http.Header{"Content-Type": {"application/json"}}, StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":[{"url":"https://example.test/image.png"}]}`)), QuotaUnits: 1}, nil
}

func TestWebPreparationFailoverAndScope(t *testing.T) {
	f := newImageJobFixture(t, 2)
	a := &webProfileFixture{asyncImageAdapter: f.adapter, invalid: f.accounts[0].ID}
	f.service.providers = provider.NewRegistry(a)
	send := func(model string, i int) {
		res, err := f.service.GenerateImage(t.Context(), ImageInput{RequestID: fmt.Sprint("safe-", i), ClientKey: f.key, PublicModel: model, Prompt: "fox", Count: 1})
		if err != nil {
			t.Fatal(err)
		}
		_ = readFanned(t, res)
	}
	for i := range 3 {
		send("gpt-image-2", i)
	}
	good := f.accounts[1].ID
	if !slices.Equal(a.calls, []uint64{a.invalid, good, a.invalid, good, good}) {
		t.Fatalf("web accounts=%v", a.calls)
	}
	if billed, reserved := f.billing(t); billed != 3*400000000 || reserved != 0 {
		t.Fatalf("billed=%d reserved=%d", billed, reserved)
	}
	send("codex-gpt-image-2", 4)
	if a.calls[len(a.calls)-1] != a.invalid {
		t.Fatal("Web failure poisoned Codex")
	}
	h := &f.service.selector.webImages
	now := time.Now().Add(3 * time.Minute)
	if !h.begin(a.invalid, now) || h.begin(a.invalid, now) {
		t.Fatal("expected one recovery probe")
	}
	h.observe(a.invalid, nil, true, false, now)
	if !h.begin(a.invalid, now) || !h.begin(a.invalid, now) {
		t.Fatal("successful probe did not recover")
	}
}

func TestWebTransparentFailureIsDiagnosticOnly(t *testing.T) {
	f := newImageJobFixture(t, 2)
	a := &webProfileFixture{asyncImageAdapter: f.adapter, invalid: f.accounts[0].ID, mismatch: true}
	f.service.providers = provider.NewRegistry(a)
	ctx := t.Context()
	assets := f.service.mediaAssets.(*mediaapp.Service)
	in := ImageInput{ClientKey: f.key, PublicModel: "gpt-image-2", Prompt: "fox", Count: 1, Background: "transparent"}
	for i := range 2 {
		in.RequestID = fmt.Sprint("alpha-", i)
		_, err := f.service.GenerateImage(ctx, in)
		if !errors.Is(err, provider.ErrImageBackgroundMismatch) || len(a.calls) != i+1 {
			t.Fatalf("unexpected retry %v %v", a.calls, err)
		}
		j := historyRow(t, assets, in.RequestID)
		if j.Status != media.StatusFailed || j.ErrorCode != provider.ImageBackgroundMismatch || j.Phase != "validation" || j.Params.SyncImage.Delivered != 0 || len(j.ImageAssetIDs()) != 0 {
			t.Fatalf("bad history: %+v", j)
		}
		asset, body, err := assets.OpenRejectedImage(ctx, j.ID)
		if err != nil {
			t.Fatal(err)
		}
		body.Close()
		if _, _, err := assets.OpenImage(ctx, asset.ID); !errors.Is(err, mediaapp.ErrAssetNotFound) {
			t.Fatal("private diagnostic is public")
		}
	}
	if billed, reserved := f.billing(t); billed != 0 || reserved != 0 {
		t.Fatal("charged for mismatched output")
	}
	for i, bg := range []string{"transparent", "auto"} {
		in.Background = bg
		in.RequestID = fmt.Sprint("ok-", i)
		res, err := f.service.GenerateImage(ctx, in)
		if err != nil {
			t.Fatal(err)
		}
		_ = readFanned(t, res)
	}
	if !slices.Equal(a.calls, []uint64{a.invalid, a.invalid, f.accounts[1].ID, a.invalid}) {
		t.Fatalf("wrong alpha preference: %v", a.calls)
	}
}

func TestWebAsyncPreparationFailover(t *testing.T) {
	f := newImageJobFixture(t, 2)
	f.adapter.submit = func(r provider.ImageJobRequest, save func(provider.ImageCheckpoint) error) (provider.ImageCheckpoint, error) {
		if r.Credential.ID == f.accounts[0].ID {
			return provider.ImageCheckpoint{}, provider.ErrImagePrepareUnavailable
		}
		cp := provider.ImageCheckpoint{Submitted: true, UpstreamID: "conv"}
		return cp, save(cp)
	}
	job := f.create(t, ImageJobInput{Prompt: "test"})
	f.service.processMediaJob(t.Context(), job.ID)
	done := f.job(t, job.ID)
	if done.Status != media.StatusCompleted || done.AccountID != f.accounts[1].ID || len(f.adapter.Calls()) != 4 {
		t.Fatalf("job=%+v calls=%v", done, f.adapter.Calls())
	}
}

func TestWebImagePrepareLimitAndPin(t *testing.T) {
	for _, pinned := range []bool{false, true} {
		f := newImageJobFixture(t, 5)
		f.service.UpdateMaxAttempts(-1)
		f.service.providers = provider.NewRegistry(&rejectedImageFixture{asyncImageAdapter: f.adapter, failure: &provider.ImageStageError{Stage: "prepare", Cause: provider.ErrImagePrepareUnavailable}})
		ctx := t.Context()
		want := 3
		if pinned {
			ctx = WithCreativeAccount(ctx, f.accounts[0].ID)
			want = 1
		}
		_, err := f.service.GenerateImage(ctx, ImageInput{RequestID: "prepare-boundary", ClientKey: f.key, PublicModel: "gpt-image-2", Prompt: "fox", Count: 1})
		if !errors.Is(err, provider.ErrImagePrepareUnavailable) || len(f.adapter.Calls()) != want {
			t.Fatalf("pin=%v calls=%v err=%v", pinned, f.adapter.Calls(), err)
		}
		if billed, reserved := f.billing(t); billed != 0 || reserved != 0 {
			t.Fatal("charged on prepare")
		}
	}
}
