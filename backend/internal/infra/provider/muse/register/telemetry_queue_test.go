package register

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestTelemetryResponseClassification(t *testing.T) {
	for _, tc := range []struct {
		kind       string
		status     int
		body, want string
		accepted   int // -1 denotes unknown, not a server-reported zero
	}{
		{"falco", 200, `{"success":true,"accepted":2}`, "accepted", 2},
		{"falco", 200, `{"success":false,"accepted":0}`, "rejected", 0},
		{"falco", 200, `{"success":false,"accepted":2}`, "rejected", 2},
		{"falco", 200, `{"success":true,"accepted":1}`, "partial", 1},
		{"falco", 200, `{"success":true,"accepted":0}`, "rejected", 0},
		{"falco", 200, `{"success":true,"accepted":2,"errors":[{}]}`, "rejected", 2},
		{"falco", 200, `{"success":true}`, "unconfirmed", -1},
		{"falco", 200, `{"accepted":2}`, "unconfirmed", 2},
		{"falco", 202, `{"success":true,"accepted":2}`, "http_error", -1},
		{"caa", 202, `{"accepted":2}`, "accepted", 2},
		{"caa", 200, `{"accepted":1}`, "partial", 1},
		{"caa", 202, `{"success":false}`, "rejected", -1},
		{"caa", 202, `{"error":"denied"}`, "rejected", -1},
		{"caa", 202, "", "unconfirmed", -1},
		{"caa", 200, `{}`, "unconfirmed", -1},
		{"caa", 503, `{"accepted":2}`, "http_error", -1},
		{"falco", 200, "<html>", "invalid_response", -1},
		{"falco", 200, `{"accepted":3}`, "invalid_response", -1},
		{"falco", 200, `{"accepted":-1}`, "invalid_response", -1},
		{"falco", 200, `{"accepted":1.5}`, "invalid_response", -1},
		{"caa", 202, `{"accepted":"2"}`, "invalid_response", -1},
		{"caa", 202, `{"success":null}`, "invalid_response", -1},
		{"caa", 202, `{"accepted":null}`, "invalid_response", -1},
		{"caa", 202, strings.Repeat(" ", maxTelemetryBytes+1), "invalid_response", -1},
	} {
		got, n := reportOutcome(tc.kind, tc.status, []byte(tc.body), 2)
		if got != tc.want || (tc.accepted < 0) != (n == nil) || (n != nil && *n != tc.accepted) {
			t.Errorf("%s %d expected %s/%d, got %s/%v", tc.kind, tc.status, tc.want, tc.accepted, got, n)
		}
	}
}

func TestTelemetryNeverDelaysDispatchOrMutatesSession(t *testing.T) {
	var output bytes.Buffer
	reporter := NewTelemetry(slog.New(slog.NewJSONHandler(&output, nil)))
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	var invalidCookie atomic.Bool
	r := pageTestRegistrar(t, func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/":
			io.WriteString(w, "ok")
		case "/api/auth/native/restart":
			w.WriteHeader(201)
			io.WriteString(w, `{"csrf_token":"fixture"}`)
		case "/api/auth/native/send-otp":
			if strings.Contains(req.Header.Get("Cookie"), "private-update") {
				invalidCookie.Store(true)
			}
			io.WriteString(w, `{"flow":"register"}`)
		case "/api/auth/caa-events":
			if !strings.Contains(req.Header.Get("Cookie"), "private-marker") {
				invalidCookie.Store(true)
			}
			if calls.Add(1) == 1 {
				close(started)
				select {
				case <-release:
				case <-req.Context().Done():
					return
				}
			}
			w.Header().Add("Set-Cookie", "test=private-update; Path=/")
			io.WriteString(w, `{"accepted":0,"success":false,"error":"private-reply"}`)
		default:
			t.Error("unexpected request", req.URL.Path)
		}
	})
	t.Cleanup(reporter.Close)
	r.cookieHost = "muse.ai"
	r.cfg.Telemetry = reporter
	r.cfg.CaaEnabled = true
	reporter.configure(false, true)
	reg := r.NewRegistration("private-task-id", "", "", "", TaskProxy{})
	reg.Cookies = []cookie{{Name: "test", Value: "private-marker", Domain: ".muse.ai", Path: "/"}}
	done := make(chan error, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() { _, err := r.Start(ctx, reg, "private@example.org", nil); done <- err }()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("no background delivery")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("dispatch blocked by optional reporting")
	}
	cancel()
	reg.Cookies[0].Value = "after-dispatch"
	close(release)
	reporter.workers.Wait()
	if calls.Load() != 4 || invalidCookie.Load() || cookieValue(reg.Cookies, "test") != "after-dispatch" {
		t.Fatal("live and background state were not isolated")
	}
	if strings.Contains(output.String(), "private") || strings.Contains(output.String(), "@") {
		t.Fatal("sensitive log data")
	}
	lines := strings.Split(strings.TrimSpace(output.String()), "\n")
	if len(lines) != 4 {
		t.Fatal("missing diagnostics")
	}
	for _, line := range lines {
		var item map[string]any
		if json.Unmarshal([]byte(line), &item) != nil || item["msg"] != "muse_telemetry" || item["report"] != "caa" || item["status"] != float64(200) || item["accepted"] != float64(0) || item["outcome"] != "rejected" || item["duration_ms"] == nil || item["submitted"] == nil || item["level"] != "WARN" {
			t.Fatal("incorrect diagnostic", line)
		}
	}
}

func TestTelemetryBoundedAndDisabledDuringReload(t *testing.T) {
	started := make(chan struct{})
	var count atomic.Int32
	var output bytes.Buffer
	reporter := NewTelemetry(slog.New(slog.NewJSONHandler(&output, nil)))
	r := pageTestRegistrar(t, func(w http.ResponseWriter, req *http.Request) {
		_, _ = io.Copy(io.Discard, req.Body)
		if count.Add(1) == 1 {
			close(started)
		}
		select {
		case <-req.Context().Done():
		case <-time.After(time.Second):
		}
	})
	t.Cleanup(reporter.Close)
	r.cfg.Telemetry = reporter
	r.cfg.FalcoEnabled = true
	reporter.configure(true, false)
	reg := r.NewRegistration("s", "", "", "", TaskProxy{})
	r.sendRegistrationTelemetry(t.Context(), reg)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("no first request")
	}
	for range maxTelemetryPending + 1 {
		r.sendRegistrationTelemetry(t.Context(), reg)
	}
	reporter.configure(false, false)
	r.sendRegistrationTelemetry(t.Context(), reg)
	reporter.Close()
	if count.Load() != 1 || !strings.Contains(output.String(), `"outcome":"queue_full"`) || !strings.Contains(output.String(), `"outcome":"cancelled"`) {
		t.Fatal("pending events not bounded or cancelled", count.Load())
	}
}

func TestTelemetryTimeoutDoesNotRetry(t *testing.T) {
	var calls atomic.Int32
	var output bytes.Buffer
	reporter := NewTelemetry(slog.New(slog.NewJSONHandler(&output, nil)))
	r := pageTestRegistrar(t, func(w http.ResponseWriter, req *http.Request) {
		calls.Add(1)
		_, _ = io.Copy(io.Discard, req.Body)
		select {
		case <-req.Context().Done():
		case <-time.After(2 * time.Second):
		}
	})
	t.Cleanup(reporter.Close)
	r.cfg.Telemetry = reporter
	r.cfg.Timeout = 150 * time.Millisecond
	r.cfg.CaaEnabled = true
	reporter.configure(false, true)
	r.caaPageShown(t.Context(), r.NewRegistration("s", "", "", "", TaskProxy{}))
	reporter.workers.Wait()
	if calls.Load() != 1 || !strings.Contains(output.String(), `"outcome":"timeout"`) || !strings.Contains(output.String(), `"accepted":null`) {
		t.Fatal("expected one timed out request with unknown acceptance", calls.Load(), output.String())
	}
}
