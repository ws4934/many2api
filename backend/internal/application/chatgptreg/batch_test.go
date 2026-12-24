package chatgptreg

import (
	"context"
	"testing"
	"time"

	chatgptregister "github.com/chenyme/grok2api/backend/internal/infra/provider/chatgpt/register"
)

func TestStartBatchSchedulesBoundedTasks(t *testing.T) {
	svc := NewService(chatgptregister.NewRegistrar(), nil, nil, nil, nil, Config{EmailProvider: "omnimail", MaxConcurrent: 2})
	view, err := svc.StartBatch(context.Background(), 0, StartInput{EmailProvider: "omnimail", Count: 5}, false)
	if err != nil {
		t.Fatalf("StartBatch: %v", err)
	}
	if view.Total != 5 {
		t.Fatalf("total = %d, want 5", view.Total)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		current, err := svc.GetBatch(view.ID)
		if err != nil {
			t.Fatalf("GetBatch: %v", err)
		}
		if current.State == "done" {
			if current.Failed != 5 || current.Succeeded != 0 || current.Pending != 0 {
				t.Fatalf("unexpected batch result: %+v", current)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("batch did not finish: %+v", current)
		}
		time.Sleep(20 * time.Millisecond)
	}
	svc.mu.Lock()
	active := svc.active
	svc.mu.Unlock()
	if active != 0 {
		t.Fatalf("active = %d, want 0", active)
	}
}

func TestAutoReplenishSettingsValidation(t *testing.T) {
	svc := NewService(chatgptregister.NewRegistrar(), nil, nil, nil, nil, Config{EmailProvider: "omnimail"})
	if _, err := svc.UpdateAutoReplenish(context.Background(), AutoReplenishSettings{Enabled: true, TargetAvailable: 10, BatchSize: 2, IntervalSeconds: 60, EmailProvider: "manual"}); err == nil {
		t.Fatal("expected manual provider to be rejected for auto replenish")
	}
	status, err := svc.UpdateAutoReplenish(context.Background(), AutoReplenishSettings{Enabled: true, TargetAvailable: 10, BatchSize: 2, IntervalSeconds: 60, EmailProvider: "icloud"})
	if err != nil {
		t.Fatalf("UpdateAutoReplenish: %v", err)
	}
	if !status.Settings.Enabled || status.Settings.EmailProvider != "icloud" || status.Settings.BatchSize != 2 {
		t.Fatalf("unexpected status: %+v", status)
	}
}
