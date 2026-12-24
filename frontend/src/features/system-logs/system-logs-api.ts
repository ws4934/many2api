import { apiRequest } from "@/shared/api/client";
import { decodeCountResult } from "@/shared/api/decoder";
import { logQuery, systemLogsSchema, videoResponses, type LogFilters, type SystemLog } from "./system-logs-model";

export function getSystemLogs(filters: LogFilters, cursor: string, signal: AbortSignal) {
  return apiRequest(`/api/admin/v1/system/logs?${logQuery(filters, cursor)}`, { signal }, (value) => systemLogsSchema.parse(value));
}

export function clearSystemLogs() {
  return apiRequest("/api/admin/v1/system/logs", { method: "DELETE", body: { all: true } }, decodeCountResult<{ deleted: number }>("deleted"));
}

// Fetch independently of list filters and pagination. The failure itself is
// the exclusive upper bound, so later attempts cannot leak into its detail.
export async function getVideoResponses(entry: SystemLog, signal: AbortSignal) {
  const direct = entry.message === "video_upstream_error";
  if (direct && entry.fields.body_part === 1 && !entry.fields.body_more) return videoResponses(entry, [entry]);
  const filters = { search: String(entry.fields.job_id), level: "", provider: entry.provider,
    accountId: entry.accountId ? String(entry.accountId) : "", requestId: entry.requestId };
  const rows: SystemLog[] = [];
  let cursor = direct ? "" : String(entry.id);
  do {
    const page = await getSystemLogs(filters, cursor, signal);
    rows.push(...page.items);
    cursor = page.nextCursor;
  } while (cursor);
  if (direct && !rows.some(row => row.id === entry.id)) rows.push(entry);
  return videoResponses(entry, rows);
}
