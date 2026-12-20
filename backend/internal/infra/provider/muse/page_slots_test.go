package muse

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/chenyme/grok2api/backend/internal/infra/provider"
)

func TestMusePagePressure(t *testing.T) {
	e := newBrowserEngine(func() Config { return Config{MaxPages: 2} }, slog.Default)
	bg := provider.WithBackgroundQuota(t.Context())
	if err := e.acquire(bg, true); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 1000 {
		wg.Go(func() {
			if err := e.acquire(bg, true); !errors.Is(err, provider.ErrQuotaDeferred) {
				t.Errorf("unexpected quota admission: %v", err)
				if err == nil {
					e.release()
				}
			}
		})
	}
	wg.Wait()
	if err := e.acquire(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	e.release()
	e.release()
	if e.active != 0 || e.quota.Len() != 0 {
		t.Fatal("leaked page or quota waiter")
	}
}

func TestMusePagePriorityAndCancellation(t *testing.T) {
	e := newBrowserEngine(func() Config { return Config{MaxPages: 1} }, slog.Default)
	if err := e.acquire(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan string, 3)
	queue := func(ctx context.Context, name string, quota bool) {
		t.Helper()
		prev := func() int { e.slotMu.Lock(); defer e.slotMu.Unlock(); return e.foreground.Len() + e.quota.Len() }
		n := prev()
		go func() {
			if err := e.acquire(ctx, quota); err != nil {
				done <- name + ":" + err.Error()
				return
			}
			done <- name
		}()
		until := time.Now().Add(time.Second)
		for prev() == n {
			if time.Now().After(until) {
				t.Fatal("did not queue", name)
			}
			time.Sleep(time.Millisecond)
		}
	}
	queue(t.Context(), "quota", true)
	queue(ctx, "canceled", false)
	queue(t.Context(), "draw", false)
	cancel()
	if got := <-done; got != "canceled:context canceled" {
		t.Fatal(got)
	}
	e.release()
	if got := <-done; got != "draw" {
		t.Fatal(got)
	}
	if err := e.acquire(provider.WithBackgroundQuota(t.Context()), true); !errors.Is(err, provider.ErrQuotaDeferred) {
		t.Fatal(err)
	}
	e.release()
	if got := <-done; got != "quota" {
		t.Fatal(got)
	}
	e.release()
	if e.active != 0 || e.quota.Len() != 0 || e.foreground.Len() != 0 {
		t.Fatal("leaked pages")
	}
}

func BenchmarkMuseBusyQuotaAdmission(b *testing.B) {
	e := newBrowserEngine(func() Config { return Config{MaxPages: 2} }, slog.Default)
	bg := provider.WithBackgroundQuota(b.Context())
	if err := e.acquire(bg, true); err != nil {
		b.Fatal(err)
	}
	defer e.release()
	b.ReportAllocs()
	for b.Loop() {
		if err := e.acquire(bg, true); err != provider.ErrQuotaDeferred {
			b.Fatal(err)
		}
	}
}

func TestMusePageLimitHotReload(t *testing.T) {
	a := NewAdapter(Config{MaxPages: 2}, nil, nil, nil, nil)
	e := a.browser.(*browserEngine)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	for range 2 {
		if err := e.acquire(ctx, false); err != nil {
			t.Fatal(err)
		}
	}
	ready := make(chan error, 2)
	for range 2 {
		go func() { ready <- e.acquire(ctx, false) }()
	}
	for {
		e.slotMu.Lock()
		queued := e.foreground.Len()
		e.slotMu.Unlock()
		if queued == 2 {
			break
		}
		if ctx.Err() != nil {
			t.Fatal("generation requests did not queue")
		}
		time.Sleep(time.Millisecond)
	}
	a.UpdateConfig(Config{MaxPages: 4})
	for range 2 {
		if err := <-ready; err != nil {
			t.Fatalf("raising page limit did not wake queued generation: %v", err)
		}
	}
	if e.active != 4 {
		t.Fatalf("active=%d", e.active)
	}
	a.UpdateConfig(Config{MaxPages: 2})
	if err := e.acquire(provider.WithBackgroundQuota(ctx), true); !errors.Is(err, provider.ErrQuotaDeferred) {
		t.Fatalf("over-admitted after shrinking pool: %v", err)
	}
	for range 4 {
		e.release()
	}
	if e.active != 0 {
		t.Fatal("leaked active pages")
	}
}
