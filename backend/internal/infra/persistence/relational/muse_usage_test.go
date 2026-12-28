package relational

import (
	"testing"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
)

func TestMuseRoutingBalancesAndScopedCooldown(t *testing.T) {
	ctx := t.Context()
	db := openTestDatabase(t)
	repo := NewAccountRepository(db)
	c, _, err := repo.UpsertByIdentity(ctx, account.Credential{Provider: account.ProviderMuse, AuthType: account.AuthTypeOAuth, Name: "muse", SourceKey: "muse:test", EncryptedAccessToken: "encrypted", Enabled: true, AuthStatus: account.AuthStatusActive, MaxConcurrent: 1})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	record := func(op string, age time.Duration, images int64, status int, code string) {
		row := requestAuditModel{AccountID: &c.ID, ClientKeyID: 1, ModelRouteID: 1, RequestID: op, Provider: "muse", UsageSource: "none", Operation: op, CreatedAt: now.Add(-age), MediaOutputImages: images, StatusCode: status, ErrorCode: code}
		if err := db.db.Create(&row).Error; err != nil {
			t.Fatal(err)
		}
	}
	record("video", account.MuseWeek, 0, 200, "")
	record("video", 24*time.Hour, 0, 200, "")
	record("video", 23*time.Hour, 0, 200, "")
	record("video", 2*time.Hour, 0, 502, "generation_failed")
	record("video", time.Hour, 0, 200, "generation_failed")
	record("image", time.Hour, 3, 200, "")
	record("image_edit", time.Hour, 1, 200, "")
	record("image", time.Hour, 1, 429, account.MuseImageLimit)
	for _, tc := range []struct {
		weekly, extra int
		mode          string
		available     int64
	}{{1, 2000000000, account.MuseWeekly, 1}, {0, 2000000000, account.MuseExtra, 1}, {0, 0, account.MuseWeekly, 0}} {
		if err := repo.ReplaceQuotaWindows(ctx, c.ID, "", now, []account.QuotaWindow{{Mode: account.MuseWeekly, Remaining: tc.weekly, Total: 100, SyncedAt: &now}, {Mode: account.MuseExtra, Remaining: tc.extra, SyncedAt: &now}}); err != nil {
			t.Fatal(err)
		}
		candidates, err := repo.ListRoutingCandidates(ctx, account.ProviderMuse, 0, account.MuseVideo2, account.MuseWeekly)
		if err != nil || len(candidates) != 1 || candidates[0].QuotaWindow == nil || candidates[0].QuotaWindow.Mode != tc.mode || candidates[0].RecentOutputs != 3 { // two deliveries and one failure
			t.Fatalf("routing %+v: %+v %v", tc, candidates, err)
		}
		summary, err := repo.Summarize(ctx, now)
		if err != nil || len(summary) != 1 || int64(summary[0].Available) != tc.available || int64(summary[0].WaitingReset) != 1-tc.available {
			t.Fatalf("summary %+v: %+v %v", tc, summary, err)
		}
	}
	until, err := repo.BlockMuseMedia(ctx, c.ID, account.MuseVideoLimit, now)
	if err != nil || !until.Equal(now.Add(65*time.Minute)) {
		t.Fatalf("until %v err %v", until, err)
	}
	stats, err := repo.MuseMediaUsage(ctx, []uint64{c.ID}, now)
	u := stats[c.ID]
	if err != nil || u.Images24h != 4 || u.Videos24h != 1 || u.Videos7d != 2 || u.VideoCooldown == nil || u.VideoCooldown.Reason != account.MuseVideoLimit || u.ImageCooldown != nil {
		t.Fatalf("stats %+v, %v", u, err)
	}
	var blocks []accountModelQuotaBlockModel
	if err := db.db.Where("account_id = ?", c.ID).Find(&blocks).Error; err != nil || len(blocks) != 2 {
		t.Fatalf("blocks: %+v %v", blocks, err)
	}
	for _, b := range blocks {
		if b.UpstreamModel != account.MuseVideo && b.UpstreamModel != account.MuseVideo2 {
			t.Fatal(b)
		}
	}
	record("video", time.Minute, 0, 429, account.MuseVideoLimit)
	if next, err := repo.BlockMuseMedia(ctx, c.ID, account.MuseVideoLimit, now); err != nil || !next.Equal(now.Add(2*time.Hour)) {
		t.Fatalf("backoff %v %v", next, err)
	}
	if _, err := repo.BlockMuseMedia(ctx, c.ID, account.MuseImageLimit, now); err != nil {
		t.Fatal(err)
	}
	stats, err = repo.MuseMediaUsage(ctx, []uint64{c.ID}, now.Add(3*time.Hour))
	if err != nil || stats[c.ID].VideoCooldown != nil || stats[c.ID].ImageCooldown == nil {
		t.Fatalf("expiry: %+v %v", stats, err)
	}
	week, err := repo.BlockMuseMedia(ctx, c.ID, account.MuseVideoWeekLimit, now)
	if err != nil || !week.Equal(now.Add(6*24*time.Hour+5*time.Minute)) {
		t.Fatalf("7d probe %v %v", week, err)
	}
	if _, err := repo.BlockMuseMedia(ctx, c.ID, account.MuseVideoLimit, now); err != nil {
		t.Fatal(err)
	}
	stats, err = repo.MuseMediaUsage(ctx, []uint64{c.ID}, now.Add(4*24*time.Hour))
	if err != nil || stats[c.ID].VideoCooldown == nil || stats[c.ID].VideoCooldown.Reason != account.MuseVideoWeekLimit {
		t.Fatalf("shorter block replaced weekly limit: %+v %v", stats, err)
	}
}
