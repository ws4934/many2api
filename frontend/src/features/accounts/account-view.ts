import { z } from "zod";
import { PAGE_SIZE_OPTIONS } from "../../shared/lib/pagination.ts";
import type { TableSort } from "../../shared/lib/table-sort.ts";

export const statusLabels = {
  active: "accounts.statusActive",
  disabled: "accounts.statusDisabled",
  reauthRequired: "accounts.statusReauthRequired",
  cooldown: "accounts.statusCooldown",
  waitingReset: "accounts.waitingReset",
  probing: "accounts.probing",
};

export const museStatusLabels = {
  museGranted: "museAccess.product.success",
  museWaitlist: "museAccess.product.waitlist",
  museVerification: "museAccess.product.checkpoint",
  museBlocked: "museAccess.product.blocked",
  museUnchecked: "museAccess.product.unknown",
  ...statusLabels,
  active: "museAccess.healthy",
};

export type AccountView = { pageSize: number; statusFilter: string; sort: TableSort };
export const defaultView: AccountView = { pageSize: PAGE_SIZE_OPTIONS[0], statusFilter: "", sort: { field: "createdAt", order: "desc" } };

// Only non-sensitive display options belong here, never queries or row selections.
const viewSchema = z.object({
  pageSize: z.literal(PAGE_SIZE_OPTIONS),
  statusFilter: z.enum(["", ...Object.keys(museStatusLabels)]),
  sort: z.object({ field: z.enum(["name", "type", "status", "createdAt"]), order: z.enum(["asc", "desc"]) }),
});

export function parseMuseView(raw: string | null): AccountView {
  if (!raw) return defaultView;
  try {
    return viewSchema.parse(JSON.parse(raw));
  } catch {
    return defaultView;
  }
}
