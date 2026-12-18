package gateway

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/account"
	"github.com/chenyme/grok2api/backend/internal/domain/media"
)

func holdImageSlot(t *testing.T, s *Selector, c account.Credential) *accountLease {
	t.Helper()
	l, err := s.claimAccountSlotTracked(t.Context(), c, nil)
	if err != nil || l == nil {
		t.Fatalf("hold slot: %v", err)
	}
	t.Cleanup(l.Release)
	return l
}

func waitImageQueue(t *testing.T, s *Selector, n int) {
	t.Helper()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); {
		s.capacityQueue.mu.Lock()
		count := s.capacityQueue.waiters.Len()
		s.capacityQueue.mu.Unlock()
		if count == n {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("expected %d waiting requests", n)
}

func TestImageQueueWakesEligibleAndDoesNotReserve(t *testing.T) {
	adapter := &singleImageAdapter{}
	f, assets := historyFixture(t, 2, adapter)
	s := f.service.selector
	s.UpdateImageCapacityWait(3 * time.Second)
	busy := make([]*accountLease, 2)
	for i, id := range f.accounts {
		c, err := s.accounts.Get(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		busy[i] = holdImageSlot(t, s, c)
	}
	type completion struct {
		index int
		err   error
	}
	done := make(chan completion, 2)
	for i, id := range f.accounts {
		go func() {
			res, err := f.service.GenerateImage(WithCreativeAccount(t.Context(), id), ImageInput{RequestID: []string{"req-first", "req-second"}[i], ClientKey: f.key, PublicModel: "img-fan", Prompt: "test", Count: 1})
			if err == nil {
				_, err = io.Copy(io.Discard, res.Body)
				res.Finalize(Usage{}, "", "")
				res.Body.Close()
			}
			done <- completion{i, err}
		}()
		waitImageQueue(t, s, i+1)
	}
	key, err := f.keys.Get(t.Context(), f.key.ID)
	if err != nil || key.ReservedUsageUSDTicks != 0 || key.BilledUsageUSDTicks != 0 {
		t.Fatal("reserved before obtaining a slot", err)
	}
	for _, i := range []int{1, 0} {
		busy[i].Release()
		select {
		case got := <-done:
			if got.index != i || got.err != nil {
				t.Fatalf("unexpected completion: %+v", got)
			}
		case <-time.After(time.Second):
			t.Fatal("slot release did not wake waiter")
		}
	}
	waitImageQueue(t, s, 0)
	if len(adapter.counts) != 2 {
		t.Fatalf("draws = %v", adapter.counts)
	}
	if j := historyRow(t, assets, "req-first"); j.Params.ImageScheduling == nil || j.Params.ImageScheduling.Busy != 1 || j.Status != media.StatusCompleted {
		t.Fatalf("job=%+v", j)
	}
}

func TestImageQueueTimeoutAndCancel(t *testing.T) {
	for _, cancelRequest := range []bool{false, true} {
		adapter := &singleImageAdapter{}
		f, assets := historyFixture(t, 1, adapter)
		s := f.service.selector
		s.UpdateImageCapacityWait(90 * time.Millisecond)
		c, err := s.accounts.Get(t.Context(), f.accounts[0])
		if err != nil {
			t.Fatal(err)
		}
		holdImageSlot(t, s, c)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			_, err := f.service.EditImage(ctx, ImageInput{RequestID: "req-timeout", ClientKey: f.key, PublicModel: "img-fan-edit", Prompt: "test", ImageURLs: []string{"data:image/png;base64,AA=="}, Count: 3})
			done <- err
		}()
		waitImageQueue(t, s, 1)
		if cancelRequest {
			cancel()
		}
		err = <-done
		cancel()
		waitImageQueue(t, s, 0)
		j := historyRow(t, assets, "req-timeout")
		stats := j.Params.ImageScheduling
		if j.Phase != "scheduling" || stats == nil || stats.Busy != 1 || len(adapter.counts) != 0 {
			t.Fatalf("job=%+v stats=%+v err=%v", j, stats, err)
		}
		if cancelRequest {
			if !errors.Is(err, context.Canceled) || j.ErrorCode != "request_canceled" {
				t.Fatalf("cancel: %v %s", err, j.ErrorCode)
			}
		} else if !isSelectionUnavailable(err, SelectionSaturated) || j.ErrorCode != "upstream_saturated" || stats.WaitMS < 80 || stats.WaitMS > 500 {
			t.Fatalf("timeout: %v %+v", err, stats)
		}
		checkFannedAudits(t, f, "req-timeout", 0, 1)
	}
}

func TestImageQueueAsyncSubmission(t *testing.T) {
	for _, action := range []string{"release", "cancel", "timeout"} {
		t.Run(action, func(t *testing.T) {
			f := newImageJobFixture(t, 1)
			s := f.service.selector
			s.UpdateImageCapacityWait(2 * time.Second)
			if action == "timeout" {
				s.UpdateImageCapacityWait(150 * time.Millisecond)
			}
			held := holdImageSlot(t, s, f.accounts[0])
			j := f.create(t, ImageJobInput{})
			if j.AccountID != 0 || j.Status != media.StatusQueued {
				t.Fatalf("premature binding %+v", j)
			}
			done := make(chan struct{})
			go func() { defer close(done); f.service.processMediaJob(t.Context(), j.ID) }()
			waitImageQueue(t, s, 1)
			switch action {
			case "release":
				held.Release()
			case "cancel":
				if _, err := f.service.CancelImageJob(t.Context(), f.key, j.ID); err != nil {
					t.Fatal(err)
				}
			}
			select {
			case <-done:
			case <-time.After(time.Second):
				t.Fatal("worker did not finish")
			}
			waitImageQueue(t, s, 0)
			stored := f.job(t, j.ID)
			if action == "release" {
				if stored.Status != media.StatusCompleted || stored.Params.ImageScheduling == nil {
					t.Fatalf("released job=%+v", stored)
				}
			} else if len(f.adapter.Calls()) != 0 || action == "cancel" && stored.Status != media.StatusCanceled || action == "timeout" && (stored.ErrorCode != "upstream_saturated" || stored.Phase != "scheduling" || stored.Params.ImageScheduling.WaitMS < 100) {
				t.Fatalf("job=%+v calls=%v", stored, f.adapter.Calls())
			}
		})
	}
}
