import assert from "node:assert/strict";
import { it } from "node:test";
import { logQuery, logReason, logReasonKey, logSummary, systemLogsSchema, videoResponses, type SystemLog } from "./system-logs-model.ts";

it("encodes literal log filters and cursor without inventing provider routes", () => {
  const query = new URLSearchParams(logQuery({ search: " CF & 100% ", level: "WARN", provider: "console", accountId: "1364", requestId: "request-1" }, "42"));
  assert.equal(query.get("search"), "CF & 100%"); assert.equal(query.get("accountId"), "1364"); assert.equal(query.get("provider"), "console"); assert.equal(query.get("cursor"), "42"); assert.equal(query.get("limit"), "50");
});
it("validates log pages and preserves structured failure details", () => {
  const page = { items: [{ id: 1, createdAt: "2026-10-29T17:00:00Z", level: "WARN", message: "account_quota_sync_failed", instanceId: "node", provider: "console", accountId: 1364, accountName: "Example account", requestId: "request-1", fields: { error: "出口被 Cloudflare 拦截", stage: "upstream", retry_after_seconds: 600 } }], nextCursor: "", status: { queueDepth: 0, dropped: 0, writeFailures: 0, lastError: "", lastFailureAt: null, lastSavedAt: null, retentionDays: 7, maxEntries: 10000 } };
  assert.equal(logReason(systemLogsSchema.parse(page).items[0]), "出口被 Cloudflare 拦截");
  assert.throws(() => systemLogsSchema.parse({ ...page, items: [{ ...page.items[0], fields: "unsafe shape" }] }));
});

it("shows the HTTP method, route and status instead of a wall of generic request events", () => {
  const entry = { id: 2, createdAt: "2026-10-29T17:00:00Z", level: "ERROR", message: "http_request", instanceId: "node", provider: "", accountId: 0, accountName: "", requestId: "request-2", fields: { method: "POST", path: "/api/admin/v1/accounts/:id/refresh-quota", status: 503, duration_ms: 8 } };
  assert.equal(logSummary(entry), "POST /api/admin/v1/accounts/:id/refresh-quota · HTTP 503 · 8 ms");
});

it("distinguishes missing Muse acknowledgements from zero accepted events", () => {
  const entry = { id: 4, createdAt: "2026-12-18T10:00:00Z", level: "WARN", message: "muse_telemetry", instanceId: "", provider: "muse", accountId: 0, accountName: "", requestId: "" };
  const fields = { report: "falco", submitted: 2, accepted: 1, outcome: "partial", status: 200, duration_ms: 17 };
  assert.equal(logSummary({ ...entry, fields }, (key) => key === "partial" ? "部分接受" : key), "Falco · 部分接受 · 1/2 · HTTP 200 · 17 ms");
  assert.equal(logSummary({ ...entry, fields: { ...fields, accepted: 0, outcome: "rejected" } }), "Falco · rejected · 0/2 · HTTP 200 · 17 ms");
  assert.equal(logSummary({ ...entry, fields: { ...fields, report: "caa", accepted: null, status: 0, outcome: "timeout" } }), "CAA · timeout · —/2 · 17 ms");
});

it("collapses repeated historical Web quota errors without hiding different failures", () => {
  const entry = { id: 1, createdAt: "2026-12-12T11:00:00Z", level: "WARN", message: "account_quota_sync_failed", instanceId: "", provider: "grok_web", accountId: 12, accountName: "", requestId: "", fields: { error: "HTTP 403\nHTTP 403" } };
  assert.equal(logReason(entry), "HTTP 403");
  assert.equal(logReason({ ...entry, fields: { error: "HTTP 403\nHTTP 502" } }), "HTTP 403\nHTTP 502");
});

it("summarizes known image and browser failures while retaining raw detail", () => {
  const base = { id: 3, createdAt: "2026-12-18T10:00:00Z", level: "ERROR", message: "image_upstream_failed", instanceId: "", provider: "chatgpt", accountId: 3, accountName: "", requestId: "req" };
  for (const [error, key] of [
    ["OpenAI image prepare returned no conduit token", "missingToken"],
    ["OpenAI image result polling deadline exceeded: upstream response contained no image reference", "missingImage"],
    ["muse browser pages busy: all 2 pages in use", "museBusy"],
    ["HTTP 429 at /backend-api/codex/images/edits: usage_limit_reached", "codexQuota"],
    ["HTTP 429 at /backend-api/codex/images/edits: rate_limit_exceeded", ""],
  ]) {
    const entry = { ...base, fields: { error } };
    assert.equal(logReasonKey(entry), key);
    assert.equal(logReason(entry), error);
  }
});

const failure: SystemLog = {
  id: 251815, createdAt: "2026-12-24T05:06:44Z", message: "video_generation_failed", level: "WARN", instanceId: "",
  provider: "muse", requestId: "request", accountId: 1954, accountName: "demo", fields: { job_id: "video_test" },
};
function upstream(id: number, attempt: number, fields: Record<string, unknown> = {}): SystemLog {
  return { ...failure, id, message: "video_upstream_error", fields: {
    job_id: "video_test", attempt, stage: "video_submit", method: "POST", path: "/chat/stream", upstream_status: 502,
    upstream_headers: { "Content-Type": ["application/json"] }, body_part: 1, body_more: false, body_truncated: false,
    upstream_body: '{"ok":false,"error":{"code":"startup_not_ready"}}', ...fields,
  } };
}

it("links the failed submission and each history response, excluding unrelated jobs and attempts", () => {
  const submit = upstream(251793, 1);
  const polls = [251794, 251800, 251809, 251814].map((id, i) => upstream(id, i + 2, {
    stage: "video_history", method: "GET", path: "/chat/history", upstream_status: 404, upstream_body: "session not found",
  }));
  const entries = [upstream(1, 1), { ...failure, id: 2 }, submit, ...polls,
    upstream(251795, 3, { job_id: "another" }), { ...upstream(251796, 4), accountId: 2 },
    { ...upstream(251797, 5), requestId: "other" }, upstream(251820, 6)];
  const result = videoResponses(failure, entries.reverse());
  assert.deepEqual(result.map(r => r.status), [502, 404, 404, 404, 404]);
  assert.equal(JSON.parse(result[0].body).error.code, "startup_not_ready");
  assert.equal(result[4].body, "session not found");
  assert.deepEqual(result[0].headers, submit.fields.upstream_headers);
  assert.equal(logSummary(submit), "POST /chat/stream · HTTP 502");
});

it("assembles a response across log parts and reports gaps, truncation and missing history", () => {
  const first = upstream(10, 1, { upstream_body: "第一段", body_more: true });
  const last = upstream(12, 1, { upstream_body: "第二段", body_part: 2 });
  const rows = [last, first];
  const response = videoResponses(failure, rows)[0];
  assert.equal(response.body, "第一段第二段");
  assert.equal(response.incomplete, false);
  assert.deepEqual(videoResponses(last, rows), [response]);
  assert.equal(videoResponses(failure, [first])[0].incomplete, true);
  assert.equal(videoResponses(failure, [last])[0].incomplete, true);
  assert.equal(videoResponses(failure, [upstream(13, 2, { body_truncated: true })])[0].incomplete, true);
  assert.deepEqual(videoResponses(failure, []), []);
});
