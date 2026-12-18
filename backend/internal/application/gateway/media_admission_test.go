package gateway

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/chenyme/grok2api/backend/internal/domain/media"
)

func TestVideoAdmissionWaitsAndFencesCancellation(t *testing.T) {
	for _, cancel := range []bool{false, true} {
		f, a := newNativeVideoFixture(t, 100)
		ctx := t.Context()
		c, err := f.accounts.Get(ctx, f.ids[0])
		if err != nil {
			t.Fatal(err)
		}
		var busy []*accountLease
		for i := 0; i < int(c.MaxConcurrent); i++ {
			busy = append(busy, holdImageSlot(t, f.service.selector, c))
		}
		input := VideoInput{ClientKey: f.key, PublicModel: "Console/grok-imagine-video-1.5", Prompt: "fox", RequestID: "wait-video", Duration: 6, Resolution: "720p", IdempotencyKey: "queued-video"}
		job, err := f.service.CreateVideo(ctx, input)
		if err != nil || job.Status != media.StatusQueued || job.AccountID != 0 {
			t.Fatalf("admission: %+v %v", job, err)
		}
		done := make(chan struct{})
		go func() { defer close(done); f.service.processMediaJob(ctx, job.ID) }()
		waitImageQueue(t, f.service.selector, 1)
		for start := time.Now(); ; {
			stored, err := f.jobs.GetMediaJob(ctx, job.ID, f.key.ID)
			if err != nil {
				t.Fatal(err)
			}
			if stored.Phase == "waiting_account" && stored.Params.ImageScheduling != nil {
				break
			}
			if time.Since(start) > time.Second {
				t.Fatal("waiting phase not persisted")
			}
			time.Sleep(time.Millisecond)
		}
		again, err := f.service.CreateVideo(ctx, input)
		if err != nil || again.ID != job.ID {
			t.Fatalf("unexpected duplicate: %v", err)
		}
		if cancel {
			if _, err = f.service.CancelMediaJob(ctx, job.ID); err != nil {
				t.Fatal(err)
			}
		}
		busy[0].Release()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("worker stuck")
		}
		stored, err := f.jobs.GetMediaJob(ctx, job.ID, f.key.ID)
		if err != nil {
			t.Fatal(err)
		}
		if cancel {
			if stored.Status != media.StatusCanceled || len(a.calls) != 0 {
				t.Fatalf("canceled work submitted: %+v", a.calls)
			}
			f.checkBilling(t, 0)
		} else {
			if stored.Status != media.StatusCompleted || len(a.calls) != 1 || stored.Params.ImageScheduling == nil || stored.Params.ImageScheduling.Busy != 1 {
				t.Fatalf("status=%s err=%s calls=%v", stored.Status, stored.ErrorCode, a.calls)
			}
			f.checkBilling(t, 84)
		}
	}
}

func TestVideoRefusalVisibleWithoutBilling(t *testing.T) {
	f, a := newNativeVideoFixture(t, 100)
	ctx := context.Background()
	c, err := f.accounts.Get(ctx, f.ids[0])
	if err != nil {
		t.Fatal(err)
	}
	until := time.Now().Add(time.Minute)
	if err = f.accounts.UpdateHealth(ctx, c.ID, c.Provider, 0, &until, "busy", false); err != nil {
		t.Fatal(err)
	}
	_, err = f.service.CreateVideo(ctx, VideoInput{ClientKey: f.key, PublicModel: "Console/grok-imagine-video-1.5", Prompt: "fox", RequestID: "declined", Duration: 6, Resolution: "720p"})
	var rejection *SelectionUnavailableError
	if !errors.As(err, &rejection) {
		t.Fatalf("err=%v", err)
	}
	records, n, err := f.audits.List(ctx, 0, 10)
	if err != nil || n != 1 || records[0].StatusCode != rejection.HTTPStatus() || records[0].RequestID != "declined" || records[0].AccountID != nil || len(a.calls) != 0 {
		t.Fatalf("audit=%+v err=%v", records, err)
	}
	f.checkBilling(t, 0)
}
