import { z } from "zod";

export const modes = ["register", "login", "rebind", "batch", "pool", "records", "stats"] as const;

export const maxBackupProxies = 5;
const selectionId = z.string().regex(/^[1-9]\d{0,18}$/);
const taskId = z.string().regex(/^[a-zA-Z0-9_-]{1,96}$/).nullable().catch(null);
const inviteMode = z.enum(["global", "none", "custom"]).catch("global");
const rebindChoices = z.object({
  provider: z.enum(["manual", "omnimail", "icloud"]).optional().catch(undefined),
  domain: z.string().max(253).regex(/^[a-zA-Z0-9.-]*$/).optional().catch(undefined),
  country: z.string().regex(/^[a-zA-Z]{0,2}$/).catch("SG"),
  deleteOld: z.boolean().default(false).catch(false),
});

// Parse on write as well as read. Only references and control values belong
// here, never an email, imported mailbox line, invite code or server response.
const view = z.object({
  mode: z.enum(modes).catch("register"),
  proxyProfileId: selectionId.catch(""),
  autoRotateProxy: z.boolean().catch(false),
  retryLoginSid: z.boolean().optional().catch(false),
  backupProxyIds: z.array(selectionId).max(maxBackupProxies).optional().catch(undefined),
  poolId: z.string().regex(/^(?:review:)?[1-9]\d{0,18}$/).catch("auto"),
  rebindNodeId: selectionId.catch(""),
  rebindAccountId: selectionId.catch(""),
  rebindDraft: rebindChoices.optional().catch(undefined),
  followUpDraft: rebindChoices.optional().catch(undefined),
  autoRebind: z.boolean().catch(false),
  usePool: z.boolean().catch(false),
  registerInvite: inviteMode,
  batchInvite: inviteMode,
  sessionId: taskId,
  loginSessionId: taskId.optional(),
  rebindSessionId: taskId.optional(),
  seenChildId: taskId.optional(),
  batchId: taskId,
}).transform((data) => {
  const backupProxyIds = data.proxyProfileId ? [...new Set(data.backupProxyIds)].filter((id) => id !== data.proxyProfileId) : [];
  // An explicitly empty selection is valid for a template. Missing, malformed
  // or self-only selections must not opt a task into rotation on restore.
  const validSelection = data.backupProxyIds?.length === 0 || backupProxyIds.length > 0;
  return {
    ...data, backupProxyIds,
    autoRotateProxy: !!data.proxyProfileId && data.autoRotateProxy && validSelection,
    retryLoginSid: !!data.proxyProfileId && data.retryLoginSid === true,
  };
});

export function parseRegistrationView(raw: string | null) {
  try {
    return view.parse(JSON.parse(raw || "{}"));
  } catch {
    return view.parse({});
  }
}

export function serializeRegistrationView(input: z.input<typeof view>) {
  return JSON.stringify(view.parse(input));
}

// Older preferences had one task reference shared by all tabs.
export function restoreTaskIds(saved: ReturnType<typeof parseRegistrationView>) {
  const legacy = saved.loginSessionId === undefined && saved.rebindSessionId === undefined;
  const slot = legacy && (saved.mode === "login" || saved.mode === "rebind") ? saved.mode : "register";
  return {
    register: slot === "register" ? saved.sessionId : null,
    login: slot === "login" ? saved.sessionId : saved.loginSessionId ?? null,
    rebind: slot === "rebind" ? saved.sessionId : saved.rebindSessionId ?? null,
  };
}
