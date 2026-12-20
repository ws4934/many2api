package gateway

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	accountapp "github.com/chenyme/grok2api/backend/internal/application/account"
	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/domain/media"
	"github.com/chenyme/grok2api/backend/internal/infra/persistence/relational"
	"github.com/chenyme/grok2api/backend/internal/infra/provider"
	"github.com/chenyme/grok2api/backend/internal/infra/provider/muse"
	"github.com/chenyme/grok2api/backend/internal/infra/runtime/memory"
)

func TestMuseRankingUsesMediaDemandAndWeeklyBeforeExtra(t *testing.T) {
	values := []account.RoutingCandidate{
		{RecentOutputs: 1, QuotaWindow: &account.QuotaWindow{Mode: account.MuseWeekly, Remaining: 3}},
		{RecentOutputs: 5, QuotaWindow: &account.QuotaWindow{Mode: account.MuseWeekly, Remaining: 40}},
		{RecentOutputs: 0, QuotaWindow: &account.QuotaWindow{Mode: account.MuseExtra, Remaining: 50000}},
	}
	for i := range values {
		values[i].Credential.Provider = account.ProviderMuse
	}
	for _, pair := range [][2]int{{0, 1}, {1, 2}, {0, 2}} {
		a, b := pair[0], pair[1]
		if !candidateScoreBetter(values, candidateScore{index: a}, candidateScore{index: b}) || candidateScoreBetter(values, candidateScore{index: b}, candidateScore{index: a}) {
			t.Fatal(pair)
		}
		l := segmentedSelectorCohort{museExtra: values[a].UsingMuseExtra(), recentOutputs: values[a].RecentOutputs}
		r := segmentedSelectorCohort{museExtra: values[b].UsingMuseExtra(), recentOutputs: values[b].RecentOutputs}
		if !segmentedSelectorCohortBetter(l, r) || segmentedSelectorCohortBetter(r, l) {
			t.Fatal(pair)
		}
	}
	if account.DebitsRequestUnits(account.MuseWeekly) || account.DebitsRequestUnits(account.MuseExtra) || !account.DebitsRequestUnits("image_gen") {
		t.Fatal("unit debit mismatch")
	}
}
func TestMuseCooldownBoundaries(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		age      time.Duration
		failures int
		want     time.Duration
	}{
		{0, 0, time.Hour}, {23*time.Hour + 55*time.Minute, 0, 30 * time.Minute}, {5 * time.Hour, 0, 6 * time.Hour}, {0, 2, 4 * time.Hour}, {0, 50, 6 * time.Hour},
	} {
		var oldest time.Time
		if tc.age != 0 {
			oldest = now.Add(-tc.age)
		}
		if got := account.MuseCooldown(now, oldest, tc.failures, 24*time.Hour); got != tc.want {
			t.Fatalf("got %v want %v", got, tc.want)
		}
	}
}

type museTestLimit struct{ safe bool }

func (e museTestLimit) Error() string            { return "media limit" }
func (e museTestLimit) HTTPStatusCode() int      { return 429 }
func (e museTestLimit) SafeToResubmit() bool     { return e.safe }
func (e museTestLimit) VideoQuotaReason() string { return account.MuseVideoWeekLimit }
func (e museTestLimit) ExhaustedVideoModels() []string {
	return []string{account.MuseVideo, account.MuseVideo2}
}
func (e museTestLimit) ExhaustedImageModels() []string {
	return []string{account.MuseImage, account.MuseImage2}
}

type museMediaStub struct {
	*muse.Adapter
	safe                   bool
	videos, images         []uint64
	videoFiles, imageFiles []provider.ReferenceFile
}

func (m *museMediaStub) GenerateVideo(_ context.Context, r provider.VideoRequest) (provider.VideoResult, error) {
	m.videoFiles = r.Files
	m.videos = append(m.videos, r.Credential.ID)
	if len(m.videos) == 1 {
		if err := r.SaveCheckpoint(`{"thread":"/thread/video"}`); err != nil {
			return provider.VideoResult{}, err
		}
		stage := provider.VideoStagePoll
		if m.safe {
			if err := r.SaveCheckpoint(""); err != nil {
				return provider.VideoResult{}, err
			}
			stage = provider.VideoStageCreate
		}
		return provider.VideoResult{}, provider.WrapVideoStage(stage, 0, museTestLimit{m.safe})
	}
	return provider.VideoResult{AssetID: "video_asset_muse_fixture", ContentType: "video/mp4"}, nil
}
func (m *museMediaStub) GenerateImage(_ context.Context, r provider.ImageGenerationRequest) (*provider.Response, error) {
	m.imageFiles = r.Files
	m.images = append(m.images, r.Credential.ID)
	if len(m.images) == 1 {
		return nil, museTestLimit{m.safe}
	}
	return &provider.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"data":[{"url":"https://example.test/image"}]}`)), QuotaUnits: 1}, nil
}
func TestMuseMediaFailoverScopes(t *testing.T) {
	for _, safe := range []bool{true, false} {
		ctx := t.Context()
		f := newNativeImageFixture(t)
		a := &museMediaStub{Adapter: muse.NewAdapter(muse.Config{}, nil, nil, nil, nil), safe: safe}
		registry := provider.NewRegistry(a)
		f.service.providers = registry
		f.service.selector.tierOrders = registry
		f.service.accounts = accountapp.NewService(f.accounts, f.audits, memory.NewDeviceSessionStore(), memory.NewStickyStore(), registry, testCipher(t), nil)
		f.service.ConfigureMedia(f.jobs, 2)
		if err := f.service.models.(*relational.ModelRepository).UpsertRoutes(ctx, muse.Routes()); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		for _, name := range []string{"a", "b"} {
			c, _, err := f.accounts.UpsertByIdentity(ctx, account.Credential{Provider: account.ProviderMuse, AuthType: account.AuthTypeOAuth, Name: name, SourceKey: name, EncryptedAccessToken: "test-only", Enabled: true, AuthStatus: account.AuthStatusActive, MaxConcurrent: 1})
			if err != nil {
				t.Fatal(err)
			}
			f.ids = append(f.ids, c.ID)
			weekly := 1
			if name == "b" {
				weekly = 0
			}
			if err := f.accounts.SaveQuotaWindows(ctx, c.ID, "", now, []account.QuotaWindow{{Mode: account.MuseWeekly, Remaining: weekly, Total: 100, SyncedAt: &now}, {Mode: account.MuseExtra, Remaining: 200, SyncedAt: &now}}); err != nil {
				t.Fatal(err)
			}
		}
		file := provider.ReferenceFile{URL: "https://example.test/brief", Filename: "brief.md", RequiresFileRef: true}
		job, err := f.service.CreateVideo(ctx, VideoInput{Files: []provider.ReferenceFile{file}, RequestID: "muse-video", ClientKey: f.key, PublicModel: "muse/muse-video-2.0", Prompt: "draw", Duration: 5})
		if err != nil {
			t.Fatal(err)
		}
		f.service.processMediaJob(ctx, job.ID)
		stored, err := f.jobs.GetMediaJob(ctx, job.ID, f.key.ID)
		if err != nil || safe && (stored.Status != media.StatusCompleted || len(a.videos) != 2) || !safe && (stored.ErrorCode != account.MuseVideoWeekLimit || len(a.videos) != 1) {
			t.Fatalf("safe=%v video status=%v code=%s err=%v calls=%v", safe, stored.Status, stored.ErrorCode, err, a.videos)
		}
		res, err := f.service.GenerateImage(ctx, ImageGenerationInput{Files: []provider.ReferenceFile{file}, RequestID: "muse-image", ClientKey: f.key, PublicModel: "muse/muse-image-2.0", Prompt: "draw", Count: 1, ResponseFormat: "url"})
		if safe {
			if err != nil || len(a.images) != 2 {
				t.Fatalf("image error %v calls=%v", err, a.images)
			}
			readFanned(t, res)
		} else if err == nil || len(a.images) != 1 {
			t.Fatalf("replayed image %v calls=%v", err, a.images)
		}
		if len(a.imageFiles) != 1 || len(a.videoFiles) != 1 || a.imageFiles[0] != file || a.videoFiles[0] != file {
			t.Fatal("lost reference file during job execution or failover")
		}
		if a.images[0] != f.ids[0] || a.videos[0] != f.ids[0] {
			t.Fatalf("extra spent before weekly: %v %v", a.images, a.videos)
		}
		view, err := f.service.accounts.Get(ctx, f.ids[0])
		if err != nil || view.MuseMedia == nil || view.MuseMedia.ImageCooldown == nil || view.MuseMedia.VideoCooldown == nil || view.MuseMedia.VideoCooldown.Reason != account.MuseVideoWeekLimit {
			t.Fatalf("account blocks: %+v %v", view.MuseMedia, err)
		}
		windows, err := f.accounts.GetQuotaWindows(ctx, f.ids)
		if err != nil {
			t.Fatal(err)
		}
		for id, ws := range windows {
			for _, w := range ws {
				if w.Mode == account.MuseWeekly && id == f.ids[0] && w.Remaining != 1 || w.Mode == account.MuseExtra && w.Remaining != 200 {
					t.Fatalf("unexpected debit %+v", w)
				}
			}
		}
	}
}
