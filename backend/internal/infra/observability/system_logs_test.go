package observability

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/chenyme/grok2api/backend/internal/domain/systemlog"
)

type collectingSink struct{ entries []systemlog.Entry }

func (s *collectingSink) Enqueue(entry systemlog.Entry) { s.entries = append(s.entries, entry) }

func TestSystemLogsRedactBoundPreserveContextAndStdout(t *testing.T) {
	var stdout bytes.Buffer
	sink := &collectingSink{}
	logger := WithSystemLogs(slog.New(slog.NewJSONHandler(&stdout, nil)), sink, "node-1").With("account_id", 42, "provider", "console", "request_id", "req-1")
	logger.Warn("account_quota_sync_failed", "error", "GET https://user:secret-value@upstream.test/path?signature=secret-value", "headers", map[string]any{"Authorization": "Bearer secret-value", "SSO": "secret-value"}, "payload", map[string]any{"workosSession": "secret-value", "nested": []any{map[string]any{"api_key": "secret-value"}}})
	if len(sink.entries) != 1 {
		t.Fatalf("entries = %d", len(sink.entries))
	}
	entry := sink.entries[0]
	encoded, _ := json.Marshal(entry)
	if strings.Contains(string(encoded), "secret-value") {
		t.Fatalf("leak: %s", encoded)
	}
	if entry.AccountID != 42 || entry.Provider != "console" || entry.RequestID != "req-1" || entry.InstanceID != "node-1" || entry.Level != "WARN" {
		t.Fatalf("context = %+v", entry)
	}
	if !strings.Contains(stdout.String(), "account_quota_sync_failed") {
		t.Fatal("original logger lost")
	}
	logger.Info("egress_probe_succeeded")
	if len(sink.entries) != 1 || !strings.Contains(stdout.String(), "egress_probe_succeeded") {
		t.Fatal("info must reach stdout only")
	}
	logger.WithGroup("group").Warn("grouped", "accessToken", "secret-value", "safe", "retained")
	encoded, _ = json.Marshal(sink.entries[1])
	if strings.Contains(string(encoded), "secret-value") || !strings.Contains(string(encoded), "retained") {
		t.Fatalf("group: %s", encoded)
	}
	logger.Error("large", "large", strings.Repeat("中", 100000), "nested", []any{strings.Repeat("x", 50000)})
	encoded, _ = json.Marshal(sink.entries[2].Fields)
	if len(encoded) > 8220 {
		t.Fatalf("fields bytes=%d", len(encoded))
	}
}
func TestHTTPRequestsStayOnAccessStream(t *testing.T) {
	var output bytes.Buffer
	sink := &collectingSink{}
	logger := WithSystemLogs(slog.New(slog.NewJSONHandler(&output, nil)), sink, "node")
	logger.Warn("http_request", "path", "/404.html", "status", 404)
	logger.Error("http_request", "path", "/v1/responses", "status", 503)
	logger.Error("quota_refresh_failed", "status", 403)
	if strings.Count(output.String(), "http_request") != 2 || len(sink.entries) != 1 || sink.entries[0].Message != "quota_refresh_failed" {
		t.Fatalf("events=%+v output=%s", sink.entries, output.String())
	}
}

func TestBoundedFieldsPreserveIdentityAndRedactSessionValues(t *testing.T) {
	sink := &collectingSink{}
	logger := WithSystemLogs(slog.New(slog.DiscardHandler), sink, "node")
	const id uint64 = 1<<55 + 123
	logger.Warn("rotate", "account_id", id, "hatch_sess", "fixture-secret", "rotation_token", "fixture-secret", "hatch_sess_rotated", true, "detail", "hatch_vml=fixture-secret; hatch_gw=fixture-secret", "client", "g2a_demo_fixture-secret-123456", "array", []string{strings.Repeat("中", 2048), strings.Repeat("中", 2048), strings.Repeat("中", 2048), strings.Repeat("中", 2048), strings.Repeat("中", 2048)})
	entry := sink.entries[0]
	fields, err := json.Marshal(entry.Fields)
	if err != nil || entry.AccountID != id || entry.Fields["hatch_sess_rotated"] != true || entry.Fields["_truncated"] != true || len(fields) > 8192 || bytes.Contains(fields, []byte("fixture-secret")) {
		t.Fatalf("account=%d length=%d err=%v", entry.AccountID, len(fields), err)
	}
}
