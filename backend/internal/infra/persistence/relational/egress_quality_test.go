package relational

import (
	"errors"
	"testing"
	"time"

	"github.com/chenyme/grok2api/backend/internal/application/egress"
	"github.com/chenyme/grok2api/backend/internal/domain/audit"
	domain "github.com/chenyme/grok2api/backend/internal/domain/egress"
	infra "github.com/chenyme/grok2api/backend/internal/infra/egress"
	"github.com/chenyme/grok2api/backend/internal/repository"
)

func TestGuardHoldDoesNotToggleAdminOrUseFallbackCapacity(t *testing.T) {
	db := openTestDatabase(t)
	ctx := t.Context()
	cipher := egressOperationsCipher(t)
	repo := NewEgressRepository(db)
	service := egress.NewService(repo, cipher, "")
	manager := infra.NewManager(repo, cipher)
	service.SetClearanceManager(manager)
	a := createHealthyEgressNode(t, ctx, repo, cipher, "primary", 0)
	b := createHealthyEgressNode(t, ctx, repo, cipher, "fallback", 0)
	c := createHealthyEgressNode(t, ctx, repo, cipher, "cooling", 0)
	if err := db.db.Create(&egressFallbackModel{Scope: string(domain.ScopeBuild), Mode: "fixed", NodeID: b.ID, UpdatedAt: time.Now()}).Error; err != nil {
		t.Fatal(err)
	}
	until := time.Now().UTC().Add(time.Hour)
	if err := repo.UpdateEgressNodeHealth(ctx, c.ID, .7, 1, &until, domain.LastErrorTransport); err != nil {
		t.Fatal(err)
	}
	counts, err := service.BuildCapacity(ctx)
	if err != nil || counts.Available != 1 || counts.Total != 3 {
		t.Fatal(counts, err)
	}
	if _, err := service.ChangeQualityHold(ctx, a.ID, 0, "hard_tps", 300, 1); !errors.Is(err, repository.ErrConflict) {
		t.Fatal("insufficient primary capacity", err)
	}
	if _, err := service.ChangeQualityHold(ctx, b.ID, 0, "hard_tps", 300, 0); !errors.Is(err, repository.ErrEgressFallbackInUse) {
		t.Fatal("reserved node", err)
	}
	hold, err := service.ChangeQualityHold(ctx, a.ID, 0, "hard_tps", 300, 0)
	if err != nil {
		t.Fatal(err)
	}
	n, err := repo.GetEgressNode(ctx, a.ID)
	if err != nil || !n.Enabled || !n.Isolated(time.Now()) || n.QualityReason != "hard_tps" || hold.QualityVersion != 1 {
		t.Fatal("missing hold", n, err)
	}
	if !n.Isolated(until) {
		t.Fatal("failClosed released without verification")
	}
	n.QualityFailClosed = false
	if n.Isolated(until) {
		t.Fatal("orphan hold never expires")
	}
	counts, err = service.BuildCapacity(ctx)
	if err != nil || counts.Available != 0 || counts.Isolated != 1 {
		t.Fatal(counts, err)
	}
	for _, id := range []uint64{0, a.ID} {
		l, _, err := manager.AcquireIfConfigured(infra.WithEgressNode(ctx, id), domain.ScopeBuild, "test")
		if err != nil || l == nil || l.NodeID != b.ID {
			t.Fatal("routed to isolated node", id, err)
		}
		l.Release()
	}
	l, _, err := manager.AcquireIfConfigured(infra.WithEgressNode(infra.WithQualityProbe(ctx), a.ID), domain.ScopeBuild, "probe")
	if err != nil || l.NodeID != a.ID {
		t.Fatal("could not probe held node", err)
	}
	l.Release()
	if _, err := service.ChangeQualityHold(ctx, a.ID, 0, "", 0, 0); !errors.Is(err, repository.ErrConflict) {
		t.Fatal("stale release", err)
	}
	if _, err := service.ChangeQualityHold(ctx, a.ID, 1, "", 0, 0); err != nil {
		t.Fatal(err)
	}
	n, err = repo.GetEgressNode(ctx, a.ID)
	if err != nil || !n.Enabled || n.Isolated(time.Now()) || n.QualityVersion != 2 {
		t.Fatal("release", n, err)
	}
	if _, err := service.ChangeQualityHold(ctx, a.ID, 2, "hard_tps", 300, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := service.UpdateManyEnabled(ctx, []uint64{a.ID}, false); err != nil {
		t.Fatal(err)
	}
	if _, err := service.ChangeQualityHold(ctx, a.ID, 3, "", 0, 0); !errors.Is(err, repository.ErrConflict) {
		t.Fatal("operator override lost", err)
	}
	n, err = repo.GetEgressNode(ctx, a.ID)
	if err != nil || n.Enabled {
		t.Fatal("operator disable overwritten", err)
	}
}

func TestFeedbackUsesDatabaseCountAndProtectsTargetOutage(t *testing.T) {
	db := openTestDatabase(t)
	repo := NewEgressRepository(db)
	ctx := t.Context()
	n := createHealthyEgressNode(t, ctx, repo, egressOperationsCipher(t), "feedback", 0)
	stale := n
	until := time.Now().UTC().Add(time.Minute)
	n.FailureCount, n.CooldownUntil, n.LastError = 1, &until, domain.LastErrorTarget
	// Simulate two writers using the same pre-failure snapshot.
	for range 2 {
		if err := repo.ApplyEgressFeedback(ctx, n); err != nil {
			t.Fatal(err)
		}
	}
	if err := repo.ApplyEgressFeedback(ctx, stale); !errors.Is(err, repository.ErrConflict) {
		t.Fatal("stale success", err)
	}
	if err := repo.UpdateEgressNodeProbe(ctx, n.ID, n.EncryptedProxyURL, domain.ProbeResult{Status: domain.ProbeStatusHealthy, TestedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	got, err := repo.GetEgressNode(ctx, n.ID)
	if err != nil || got.FailureCount != 2 || got.CooldownUntil == nil || time.Until(*got.CooldownUntil) < 50*time.Second {
		t.Fatal(got, err)
	}
}

func TestGuardIncrementalFeedFiltersAndResumes(t *testing.T) {
	db := openTestDatabase(t)
	repo := NewAuditRepository(db)
	ctx := t.Context()
	first, node := int64(50), uint64(3)
	sample := audit.Record{RequestID: "sample", ClientKeyID: 1, ModelRouteID: 1, Provider: "grok_build", StatusCode: 200, CreatedAt: time.Now().UTC(), Operation: audit.OperationChat, Streaming: true, FirstTokenMS: &first, DurationMS: 1000, OutputTokens: 120, EgressNodeID: &node}
	if err := repo.Create(ctx, sample); err != nil {
		t.Fatal(err)
	}
	rows, cursor, _, err := repo.GuardAudits(ctx, nil, 2, 1)
	if err != nil || len(rows) != 0 || cursor == 0 {
		t.Fatal(cursor, err)
	}
	for i := 0; i < 7; i++ {
		v := sample
		switch i {
		case 0:
			v.ClientKeyID = 2
		case 1:
			v.Operation = audit.OperationCompaction
		case 2:
			v.Streaming = false
		case 3:
			v.Provider = "chatgpt"
		case 4:
			v.StatusCode = 500
		case 5:
			v.RequestID = "first"
		case 6:
			v.RequestID = "second"
			v.CreatedAt = v.CreatedAt.Add(-time.Minute)
		}
		if err := repo.Create(ctx, v); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"first", "second"} {
		rows, next, more, err := repo.GuardAudits(ctx, &cursor, 2, 1)
		if err != nil || len(rows) != 1 || rows[0].RequestID != name || more != (name == "first") || next <= cursor {
			t.Fatal(rows, next, more, err)
		}
		cursor = next
	}
}
