import assert from "node:assert/strict";
import { it } from "node:test";
import { logQuery, logReason, logReasonKey, logSummary, systemLogsSchema } from "./system-logs-model.ts";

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
