package chatgptreg

import (
	"context"
	"testing"
	"time"

	settingsdomain "github.com/chenyme/grok2api/backend/internal/domain/settings"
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

type chatgptSettingsRepoStub struct {
	value settingsdomain.ChatGPTRegistrationSettings
	found bool
}

func (r *chatgptSettingsRepoStub) Get(context.Context) (settingsdomain.ChatGPTRegistrationSettings, bool, error) {
	return r.value, r.found, nil
}

func (r *chatgptSettingsRepoStub) Save(_ context.Context, value settingsdomain.ChatGPTRegistrationSettings) error {
	r.value, r.found = value, true
	return nil
}

func TestAutoReplenishSettingsPersistAndReload(t *testing.T) {
	repo := &chatgptSettingsRepoStub{}
	cfg := Config{EmailProvider: "omnimail"}
	svc := NewService(chatgptregister.NewRegistrar(), nil, nil, nil, nil, cfg)
	if err := svc.AttachSettingsRepository(context.Background(), repo); err != nil {
		t.Fatalf("attach: %v", err)
	}
	want := AutoReplenishSettings{Enabled: true, TargetAvailable: 8, BatchSize: 2, IntervalSeconds: 90, EmailProvider: "icloud", LoginExisting: true}
	if _, err := svc.UpdateAutoReplenish(context.Background(), want); err != nil {
		t.Fatalf("update: %v", err)
	}
	reloaded := NewService(chatgptregister.NewRegistrar(), nil, nil, nil, nil, cfg)
	if err := reloaded.AttachSettingsRepository(context.Background(), repo); err != nil {
		t.Fatalf("reload attach: %v", err)
	}
	status, err := reloaded.AutoReplenishState(context.Background())
	if err != nil {
		t.Fatalf("state: %v", err)
	}
	if status.Settings.Enabled != want.Enabled || status.Settings.TargetAvailable != want.TargetAvailable || status.Settings.BatchSize != want.BatchSize || status.Settings.IntervalSeconds != want.IntervalSeconds || status.Settings.EmailProvider != want.EmailProvider || !status.Settings.LoginExisting {
		t.Fatalf("reloaded settings = %+v", status.Settings)
	}
}

func TestSessionViewLogsIsEmptyArrayNotNull(t *testing.T) {
	sess := &session{id: "test", state: "starting", step: "准备任务"}
	view := sess.view()
	if view.Logs == nil || len(view.Logs) != 0 {
		t.Fatalf("logs = %#v, want non-nil empty slice", view.Logs)
	}
}
