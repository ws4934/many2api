import { z } from "zod";

export const systemLogSchema = z.object({
  id: z.number().int().positive(), createdAt: z.string(), level: z.string(), message: z.string(),
  instanceId: z.string(), provider: z.string(), accountId: z.number().int().nonnegative(), accountName: z.string(), requestId: z.string(),
  fields: z.record(z.string(), z.unknown()),
});
export const systemLogsSchema = z.object({
  items: z.array(systemLogSchema), nextCursor: z.string(),
  status: z.object({
    queueDepth: z.number().nonnegative(), dropped: z.number().nonnegative(), writeFailures: z.number().nonnegative(),
    lastError: z.string(), lastFailureAt: z.string().nullable(), lastSavedAt: z.string().nullable(),
    retentionDays: z.number().positive(), maxEntries: z.number().positive(),
  }),
});
export type SystemLog = z.infer<typeof systemLogSchema>;
export type SystemLogs = z.infer<typeof systemLogsSchema>;
export type LogFilters = { search: string; level: string; provider: string; accountId: string; requestId: string };

export function logQuery(filters: LogFilters, cursor: string): string {
  const params = new URLSearchParams({ limit: "50" });
  for (const [key, raw] of Object.entries({ ...filters, cursor })) {
    const value = raw.trim(); if (value) params.set(key, value);
  }
  return params.toString();
}

export function logAccountLabel(entry: SystemLog): string {
  return entry.accountId ? [entry.accountName, `#${entry.accountId}`].filter(Boolean).join(" · ") : "—";
}

export function logProbeNode(entry: SystemLog): string {
  if (entry.message !== "egress_probe_failed" && entry.message !== "egress_failure_probe_failed") return "";
  const { node_name: name, node_id: id } = entry.fields;
  return [typeof name === "string" ? name : "", typeof id === "number" && id > 0 ? `#${id}` : ""].filter(Boolean).join(" · ");
}

export function logReason(entry: SystemLog): string {
  const error = typeof entry.fields.error === "string" ? entry.fields.error : "";
  // Earlier Web quota snapshots joined identical auto and fast failures.
  if (entry.message === "account_quota_sync_failed") {
    const lines = error.split("\n");
    if (lines.length === 2 && lines[0] === lines[1]) return lines[0];
  }
  return error;
}

export function logSummary(entry: SystemLog, outcomeLabel: (value: string) => string = (value) => value): string {
  const reason = logReason(entry);
  if (reason) return reason;
  const { method, path, status, duration_ms: duration } = entry.fields;
  if (entry.message === "muse_telemetry") {
    const { report, submitted, accepted, outcome } = entry.fields;
    return [
      report === "falco" ? "Falco" : report === "caa" ? "CAA" : "",
      typeof outcome === "string" ? outcomeLabel(outcome) : "",
      typeof submitted === "number" ? `${typeof accepted === "number" ? accepted : "—"}/${submitted}` : "",
      typeof status === "number" && status > 0 ? `HTTP ${status}` : "",
      typeof duration === "number" ? `${duration} ms` : "",
    ].filter(Boolean).join(" · ");
  }
  if (entry.message === "http_request" && typeof method === "string" && typeof path === "string") {
    return `${method} ${path}${typeof status === "number" ? ` · HTTP ${status}` : ""}${typeof duration === "number" ? ` · ${duration} ms` : ""}`;
  }
  return "";
}

// Keep raw diagnostics intact in the detail view and copied JSON. Older
// installations wrote the same upstream cause under different event names.
export function logReasonKey(entry: SystemLog) {
  const reason = logReason(entry);
  if (entry.message === "image_background_mismatch" || reason.includes("fails background=transparent")) return "backgroundMismatch";
  if (reason.includes("muse browser pages busy")) return "museBusy";
  if (reason.includes("image prepare returned no conduit token")) return "missingToken";
  if (reason.includes("image result polling") && reason.includes("no image reference")) return "missingImage";
  if (reason.includes("/codex/images/") && reason.includes("usage_limit_reached")) return "codexQuota";
  return "";
}
