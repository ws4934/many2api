package provider

import (
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestCompletionReadCloserReportsCompletedTransferOnce(t *testing.T) {
	calls := 0
	var finishedErr error
	completed := false
	body := NewCompletionReadCloser(io.NopCloser(strings.NewReader("video")), func(err error, complete bool) {
		calls++
		finishedErr, completed = err, complete
	})
	if _, err := io.ReadAll(body); err != nil {
		t.Fatal(err)
	}
	if err := body.Close(); err != nil {
		t.Fatal(err)
	}
	if err := body.Close(); err != nil {
		t.Fatal(err)
	}
	if calls != 1 || finishedErr != nil || !completed {
		t.Fatalf("finish calls=%d err=%v completed=%v", calls, finishedErr, completed)
	}
}

func TestCompletionReadCloserDoesNotReportEarlyCloseAsSuccess(t *testing.T) {
	calls := 0
	completed := true
	body := NewCompletionReadCloser(io.NopCloser(strings.NewReader("video")), func(_ error, complete bool) {
		calls++
		completed = complete
	})
	buffer := make([]byte, 1)
	if _, err := body.Read(buffer); err != nil {
		t.Fatal(err)
	}
	if err := body.Close(); err != nil {
		t.Fatal(err)
	}
	if calls != 1 || completed {
		t.Fatalf("finish calls=%d completed=%v", calls, completed)
	}
}

type failingReadCloser struct{ err error }

func (value failingReadCloser) Read([]byte) (int, error) { return 0, value.err }
func (failingReadCloser) Close() error                   { return nil }

func TestCompletionReadCloserReportsReadFailure(t *testing.T) {
	want := errors.New("stream interrupted")
	var finishedErr error
	body := NewCompletionReadCloser(failingReadCloser{err: want}, func(err error, _ bool) { finishedErr = err })
	if _, err := io.ReadAll(body); !errors.Is(err, want) {
		t.Fatalf("read error = %v", err)
	}
	if err := body.Close(); err != nil {
		t.Fatal(err)
	}
	if !errors.Is(finishedErr, want) {
		t.Fatalf("finish error = %v", finishedErr)
	}
}

type interruptedBody struct{ started, stopped chan struct{} }

func (b *interruptedBody) Read([]byte) (int, error) { close(b.started); <-b.stopped; return 0, io.EOF }
func (b *interruptedBody) Close() error             { close(b.stopped); return nil }

func TestConcurrentCloseCannotReportInterruptedDownloadAsSuccess(t *testing.T) {
	source := &interruptedBody{make(chan struct{}), make(chan struct{})}
	done := make(chan struct{})
	calls := 0
	body := NewCompletionReadCloser(source, func(_ error, complete bool) {
		calls++
		if complete {
			t.Error("early close classified as successful EOF")
		}
	})
	go func() { defer close(done); _, _ = body.Read(make([]byte, 1)) }()
	<-source.started
	if err := body.Close(); err != nil {
		t.Fatal(err)
	}
	<-done
	if err := body.Close(); err != nil || calls != 1 {
		t.Fatal(err, calls)
	}
}

type closeFailure struct {
	io.Reader
	calls atomic.Int32
	err   error
}

func (b *closeFailure) Close() error {
	b.calls.Add(1)
	return b.err
}

func TestReleaseReadCloserConcurrentClose(t *testing.T) {
	source := &closeFailure{Reader: strings.NewReader("body"), err: errors.New("close failed")}
	var releases atomic.Int32
	body := NewReleaseReadCloser(source, func() {
		if source.calls.Load() != 1 {
			t.Error("released before close")
		}
		releases.Add(1)
	})
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			if err := body.Close(); !errors.Is(err, source.err) {
				t.Errorf("close error: %v", err)
			}
		})
	}
	wg.Wait()
	if source.calls.Load() != 1 || releases.Load() != 1 {
		t.Fatalf("close=%d release=%d", source.calls.Load(), releases.Load())
	}
}
