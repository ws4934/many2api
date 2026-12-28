package gateway

import (
	"context"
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

type museTimeout struct{}

func (museTimeout) Error() string       { return "Muse 回复超时" }
func (museTimeout) HTTPStatusCode() int { return 504 }

type slowMuse struct {
	*muse.Adapter
	accepted, finish chan struct{}
	fetched          int
}

func (m *slowMuse) GenerateVideo(_ context.Context, r provider.VideoRequest) (provider.VideoResult, error) {
	if err := r.SaveCheckpoint(`{"thread":"/thread/slow"}`); err != nil {
		return provider.VideoResult{}, err
	}
	if r.Prompt == "quick" {
		return provider.VideoResult{AssetID: "video_asset_muse_quick", ContentType: "video/mp4"}, nil
	}
	close(m.accepted)
	<-m.finish
	return provider.VideoResult{}, provider.WrapVideoStage(provider.VideoStagePoll, 0, museTimeout{})
}

func (m *slowMuse) FetchVideoResult(_ context.Context, _ account.Credential, _, checkpoint string, _ func(int64, int64)) (provider.VideoResult, error) {
	m.fetched++
	if m.fetched == 1 {
		return provider.VideoResult{}, museTimeout{}
	}
	return provider.VideoResult{AssetID: "video_asset_muse_late", ContentType: "video/mp4"}, nil
}

func TestSlowMuseVideoReturnsItsSlotAndCanBeFetchedLater(t *testing.T) {
	old := museVideoSlotHold
	museVideoSlotHold = 50 * time.Millisecond
	t.Cleanup(func() { museVideoSlotHold = old })
	ctx := t.Context()
	f := newNativeImageFixture(t)
	a := &slowMuse{Adapter: muse.NewAdapter(muse.Config{}, nil, nil, nil, nil), accepted: make(chan struct{}), finish: make(chan struct{})}
	registry := provider.NewRegistry(a)
	f.service.providers = registry
	f.service.selector.tierOrders = registry
	f.service.accounts = accountapp.NewService(f.accounts, f.audits, memory.NewDeviceSessionStore(), memory.NewStickyStore(), registry, testCipher(t), nil)
	f.service.ConfigureMedia(f.jobs, 2)
	if err := f.service.models.(*relational.ModelRepository).UpsertRoutes(ctx, muse.Routes()); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	c, _, err := f.accounts.UpsertByIdentity(ctx, account.Credential{Provider: account.ProviderMuse, AuthType: account.AuthTypeOAuth, Name: "only", SourceKey: "only", EncryptedAccessToken: "test-only", Enabled: true, AuthStatus: account.AuthStatusActive, MaxConcurrent: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.accounts.SaveQuotaWindows(ctx, c.ID, "", now, []account.QuotaWindow{{Mode: account.MuseWeekly, Remaining: 50, Total: 100, SyncedAt: &now}}); err != nil {
		t.Fatal(err)
	}
	create := func(prompt string) media.Job {
		t.Helper()
		job, err := f.service.CreateVideo(ctx, VideoInput{RequestID: "muse-" + prompt, ClientKey: f.key, PublicModel: "muse/muse-video-2.0", Prompt: prompt, Duration: 5})
		if err != nil {
			t.Fatal(err)
		}
		return job
	}
	read := func(id string) media.Job {
		t.Helper()
		job, err := f.jobs.GetMediaJob(ctx, id, f.key.ID)
		if err != nil {
			t.Fatal(err)
		}
		return job
	}
	slow := create("slow")
	done := make(chan struct{})
	go func() { defer close(done); f.service.processMediaJob(ctx, slow.ID) }()
	<-a.accepted
	quick := create("quick")
	f.service.processMediaJob(ctx, quick.ID) // The only account, still rendering "slow".
	if job := read(quick.ID); job.Status != media.StatusCompleted {
		t.Fatalf("slow video blocked its account: %s %s", job.Status, job.ErrorCode)
	}
	close(a.finish)
	<-done
	for i, want := range []media.Status{media.StatusFailed, media.StatusCompleted} {
		job := read(slow.ID)
		if job.Status != media.StatusFailed || job.ErrorCode != media.VideoResultTimeout || !job.CanRetryDownload() {
			t.Fatalf("round %d: %s %s", i, job.Status, job.ErrorCode)
		}
		if _, err := f.service.RetryMediaJob(ctx, slow.ID, ""); err != nil {
			t.Fatal(err)
		}
		f.service.processMediaJob(ctx, slow.ID)
		if job = read(slow.ID); job.Status != want {
			t.Fatalf("round %d: %s %s %s", i, job.Status, job.ErrorCode, job.ErrorMessage)
		}
	}
}
