package register

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/google/uuid"
)

const (
	maxTelemetryTasks   = 16
	maxTelemetryPending = 12
	maxTelemetryBytes   = 64 << 10
	reportTimeout       = 8 * time.Second
	reportLifetime      = 30 * time.Second
)

// Telemetry is shared across settings reloads. One short-lived worker drains
// each task in order. No request waits for a slot, delivery, or retry.
type Telemetry struct {
	logger  *slog.Logger
	mu      sync.Mutex
	closed  bool
	scopes  map[string]reportScope
	pending map[string][]reportJob
	workers sync.WaitGroup
}

type reportScope struct {
	ctx    context.Context
	cancel context.CancelFunc
}

type reportJob struct {
	r      *Registrar
	scope  context.Context
	state  RegistrationState
	kind   string
	target string
	count  int
	body   []byte
	queued time.Time
}

func NewTelemetry(logger *slog.Logger) *Telemetry {
	if logger == nil {
		logger = slog.Default()
	}
	return &Telemetry{logger: logger, scopes: make(map[string]reportScope), pending: make(map[string][]reportJob)}
}

func (t *Telemetry) configure(falco, caa bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return
	}
	for kind, enabled := range map[string]bool{"falco": falco, "caa": caa} {
		scope, found := t.scopes[kind]
		if enabled && !found {
			ctx, cancel := context.WithCancel(context.Background())
			t.scopes[kind] = reportScope{ctx, cancel}
		} else if !enabled && found {
			scope.cancel()
			delete(t.scopes, kind)
		}
	}
}

func (t *Telemetry) Close() {
	t.mu.Lock()
	t.closed = true
	for _, scope := range t.scopes {
		scope.cancel()
	}
	clear(t.scopes)
	t.mu.Unlock()
	t.workers.Wait()
}

func (r *Registrar) report(ctx context.Context, reg *RegistrationState, kind string, count int, envelope map[string]any) {
	t := r.cfg.Telemetry
	if t == nil || ctx.Err() != nil {
		return
	}
	// Marshal before handing off: neither nested event data nor the live
	// registration jar or callbacks may be referenced by the worker.
	path := "/api/auth/caa-events"
	if kind == "falco" {
		path = "/api/falco"
	}
	job := reportJob{r: r, kind: kind, target: r.siteURL + path, count: count, queued: time.Now(), state: RegistrationState{
		ID: reg.ID, IdentityKey: reg.IdentityKey, Lang: reg.Lang,
		EgressNodeID: reg.EgressNodeID, EgressAffinity: reg.EgressAffinity, RebindAccountID: reg.RebindAccountID,
	}}
	target, err := url.Parse(job.target)
	if err != nil {
		t.record(job, "encoding_error", 0, nil, 0)
		return
	}
	job.state.Cookies = matchingCookies(reg.Cookies, cmp.Or(r.cookieHost, target.Hostname()), target.EscapedPath())
	if reg.TaskProxy != nil {
		job.state.TaskProxy = &TaskProxy{EncryptedProxyURL: reg.TaskProxy.EncryptedProxyURL}
	}
	job.body, err = json.Marshal(envelope)
	if err != nil || len(job.body) > maxTelemetryBytes {
		t.record(job, "encoding_error", 0, nil, 0)
		return
	}
	t.mu.Lock()
	scope, enabled := t.scopes[kind]
	if !enabled {
		t.mu.Unlock()
		return
	}
	job.scope = scope.ctx
	queue, running := t.pending[reg.ID]
	if len(queue) >= maxTelemetryPending || (!running && len(t.pending) >= maxTelemetryTasks) {
		t.mu.Unlock()
		t.record(job, "queue_full", 0, nil, 0)
		return
	}
	t.pending[reg.ID] = append(queue, job)
	if !running {
		t.workers.Add(1)
		go t.drain(reg.ID)
	}
	t.mu.Unlock()
}

func (t *Telemetry) drain(id string) {
	defer t.workers.Done()
	for {
		t.mu.Lock()
		queue := t.pending[id]
		if len(queue) == 0 {
			delete(t.pending, id)
			t.mu.Unlock()
			return
		}
		job := queue[0]
		queue[0] = reportJob{}
		t.pending[id] = queue[1:]
		t.mu.Unlock()
		t.deliver(job)
	}
}

func (t *Telemetry) deliver(job reportJob) {
	if job.scope.Err() != nil {
		t.record(job, "cancelled", 0, nil, 0)
		return
	}
	start := time.Now()
	remaining := reportLifetime - start.Sub(job.queued)
	if remaining <= 0 {
		t.record(job, "expired", 0, nil, 0)
		return
	}
	timeout := min(remaining, reportTimeout)
	if job.r.cfg.Timeout > 0 {
		timeout = min(timeout, job.r.cfg.Timeout)
	}
	ctx, cancel := context.WithTimeout(job.scope, timeout)
	defer cancel()
	resp, data, err := job.r.do(ctx, &job.state, http.MethodPost, job.target, job.kind, job.body, nil)
	status := 0
	if resp != nil {
		status = resp.StatusCode
	}
	var accepted *int
	var outcome string
	switch {
	case job.scope.Err() != nil:
		outcome = "cancelled"
	case errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded):
		outcome = "timeout"
	case err != nil:
		outcome = "transport_error"
	default:
		outcome, accepted = reportOutcome(job.kind, status, data, job.count)
	}
	t.record(job, outcome, status, accepted, time.Since(start))
}

// Nil accepted means the server did not supply a trustworthy count. In
// particular a CAA 202 is not proof that every submitted event was stored.
func reportOutcome(kind string, status int, body []byte, sent int) (string, *int) {
	if status != http.StatusOK && !(kind == "caa" && status == http.StatusAccepted) {
		return "http_error", nil
	}
	if len(body) > maxTelemetryBytes || sent < 1 {
		return "invalid_response", nil
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return "unconfirmed", nil
	}
	var reply map[string]json.RawMessage
	if json.Unmarshal(body, &reply) != nil || reply == nil {
		return "invalid_response", nil
	}
	var count *int
	if raw, ok := reply["accepted"]; ok {
		if json.Unmarshal(raw, &count) != nil || count == nil || *count < 0 || *count > sent {
			return "invalid_response", nil
		}
	}
	var success *bool
	if raw, ok := reply["success"]; ok && (json.Unmarshal(raw, &success) != nil || success == nil) {
		return "invalid_response", count
	}
	if success != nil && !*success || (reply["error"] != nil && string(reply["error"]) != "null") {
		return "rejected", count
	}
	if raw := reply["errors"]; raw != nil {
		var errs []json.RawMessage
		if json.Unmarshal(raw, &errs) != nil {
			return "invalid_response", count
		}
		if len(errs) > 0 {
			return "rejected", count
		}
	}
	switch {
	case count == nil:
		return "unconfirmed", nil
	case *count == 0:
		return "rejected", count
	case *count < sent:
		return "partial", count
	case kind == "falco" && success == nil:
		return "unconfirmed", count
	default:
		return "accepted", count
	}
}

func (t *Telemetry) record(job reportJob, outcome string, status int, accepted *int, duration time.Duration) {
	// Fixed fields only. No vendor text, errors, URLs, headers or user claims.
	level := slog.LevelWarn
	if outcome == "accepted" || outcome == "cancelled" {
		level = slog.LevelInfo
	}
	var count any
	if accepted != nil {
		count = *accepted
	}
	attrs := []slog.Attr{slog.String("provider", "muse"), slog.String("report", job.kind), slog.String("outcome", outcome),
		slog.Int("submitted", job.count), slog.Any("accepted", count), slog.Int("status", status),
		slog.Int64("duration_ms", duration.Milliseconds()), slog.Int64("queue_ms", max(0, (time.Since(job.queued)-duration).Milliseconds()))}
	if id, err := uuid.Parse(job.state.ID); err == nil && id.String() == job.state.ID {
		attrs = append(attrs, slog.String("task_id", id.String()))
	}
	t.logger.LogAttrs(context.Background(), level, "muse_telemetry", attrs...)
}
