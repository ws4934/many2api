import { beginStart } from "./start-request";
import { useQuery } from "@tanstack/react-query";

import { isConnectionPhases, type ConnectionPhase } from "@/shared/api/connection";
import { ApiError, apiRequest } from "@/shared/api/client";
import { type ApiDecoder, createPaginatedDecoder, createObjectDecoder, createValidatedDecoder, hasShape, isArrayOf, isBoolean, isNumber, isOneOf, isOptional, isString } from "@/shared/api/decoder";

export type RebindProvider = "manual" | "omnimail" | "icloud";

export type MuseRegistrationOptionsDTO = {
  emailProviders: ("gmail" | "manual")[];
  defaultRebindEmailProvider: RebindProvider;
  inviteCodeCount?: number;
  batchMaxEmails?: number;
};

const registrationResults = ["success", "age", "waitlist", "face", "checkpoint", "blocked", "failed", "cancelled"] as const;
type RegistrationResult = typeof registrationResults[number];
const registrationResult = isOptional(isOneOf(...registrationResults));

const responseFormats = ["json", "html", "text", "empty", "large", "other"] as const;
export type MuseDiagnostic = {
  phases?: ConnectionPhase[];
  errorCode?: string;
  verificationKind?: string;
  upstream?: {
    status: number; format: typeof responseFormats[number]; source?: string; extracted?: boolean;
    body?: string; headers?: string; code?: string; message?: string; location?: string;
    verification?: { kind: string; field?: string; value?: string };
  };
};
const diagnosticFields = {
  phases: isOptional(isConnectionPhases),
  errorCode: isOptional(isString),
  verificationKind: isOptional(isString),
  upstream: isOptional(hasShape({
    status: (v) => typeof v === "number" && Number.isInteger(v) && v >= 100 && v < 600,
    source: isOptional(isString), extracted: isOptional(isBoolean),
    verification: isOptional(hasShape({ kind: isString, field: isOptional(isString), value: isOptional(isString) })),
    body: isOptional(isString), headers: isOptional(isString),
    format: isOneOf(...responseFormats), code: isOptional(isString), message: isOptional(isString), location: isOptional(isString),
  })),
};
const isDiagnostic = hasShape(diagnosticFields);
export function museFailure(error: unknown): MuseDiagnostic | undefined {
  if (error instanceof ApiError && error.code === "museRegistrationStartFailed" && isDiagnostic(error.details)) {
    return error.details as MuseDiagnostic;
  }
}

type TaskPrompt = MuseDiagnostic & {
  actions?: string[];
  metaAccounts?: { id: string; profiles: { name: string; platform: string }[] }[];
};

export type MuseBatchItemDTO = TaskPrompt & {
  manualReason?: string;
  registrationResult?: RegistrationResult;
  index: number;
  email: string;
  provider: string;
  state: string;
  sessionId?: string;
  result?: MuseRegistrationResultDTO;
  errorMessage?: string;
};

export type MuseBatchDTO = {
  id: string;
  state: string;
  total: number;
  completed: number;
  blocked?: number;
  waitingAccess?: number;
  registered?: number;
  loggedIn?: number;
  unclassified?: number;
  waitlisted?: number;
  verificationRequired?: number;
  cancelled?: number;
  succeeded: number;
  failed: number;
  createdAt: string;
  updatedAt: string;
  items: MuseBatchItemDTO[];
};

export type InviteMode = "global" | "custom" | "none";
type RegistrationTaskOptions = {
  proxyProfileId?: string;
  autoRotateProxy?: boolean;
  backupProxyIds?: string[];
  inviteMode?: InviteMode;
  inviteCodes?: string[];
};

export type MuseBatchInput = RegistrationTaskOptions & {
  lines: string[];
  usePool?: boolean;
};

export type MuseEmailPoolEntryDTO = {
  canReview?: boolean; canLogin?: boolean;
  state?: string; accountId?: number; reservedUntil?: string; retryAt?: string; lastVerifiedAt?: string; lastError?: string;
  id: number; kind: string; provider: string; email: string; domain?: string; status: string;
  usedAt?: string; usedFor?: string; hasCredential: boolean; createdAt: string; updatedAt: string;
};

export type MuseEmailPoolImportResultDTO = {
  imported: number; skipped: number; entries: MuseEmailPoolEntryDTO[];
};

export type MuseRegistrationResultDTO = {
  existing?: boolean; accountCreated?: boolean;
  email: string;
  frlAccountId?: string;
  vmId?: string;
  inviteCode?: string;
  ownInviteCode?: string;
  ownInviteMaxUses?: number;
  ownInviteUseCount?: number;
  ownInviteRemaining?: number;
  accountId?: number;
  keptOldEmail?: boolean;
  oldEmail?: string;
  newEmail?: string;
  boundEmail?: string;
};

export type StartupTiming = {
  dispatchPending?: boolean;
  startedAt: number;
  observedAt: number;
  proxyCheck?: boolean;
  proxyChecks?: {
    startedAt: number;
    finishedAt?: number;
    name?: string;
    exitIp?: string;
    country?: string;
    sidChanged?: boolean;
    errorCode?: string;
  }[];
  homeRetryAt?: number;
  homeRetryReason?: "timeout" | "eof";
  sidChanged?: boolean;
  inboxReadyAt?: number;
  homeAt?: number;
  authReadyAt?: number;
  sendingAt?: number;
  finishedAt?: number;
  sent: boolean;
};

export type MuseRegistrationSessionDTO = TaskPrompt & {
  egressNodeId?: number;
  bindingReview?: boolean;
  startup?: StartupTiming;
  manualReason?: string;
  manualFallback?: boolean;
  registrationResult?: RegistrationResult;
  nextSessionId?: string;
  accountId?: number;
  mailRoute?: { source: string; delivery: string };
  sessionId: string;
  kind?: string;
  state: string;
  email?: string;
  mailbox?: string;
  emailProvider?: string;
  expiresAt: string;
  logs: string[];
  result?: MuseRegistrationResultDTO;
  errorMessage?: string;
};

export type MuseRebindInput = {
  deleteOld?: boolean;
  accountId: number;
  newEmail?: string;
  emailProvider?: RebindProvider;
  omnimailDomain?: string;
  mailbox?: string;
  country?: string;
  lang?: string;
  region?: string;
  egressNodeId?: number;
  proxyProfileId?: string;
};

export type MuseLoginInput = {
  email: string;
  emailProvider: "auto" | "manual";
  proxyProfileId: string;
  retryProxySid?: boolean;
} | {
  savedAccount?: boolean;
  accountId: number;
  /** Only for an account without a saved address. */
  email?: string;
  emailProvider?: string;
  mailbox?: string;
  lang?: string;
  region?: string;
  egressNodeId?: number;
  retryProxySid?: boolean;
};

export type MuseInviteOwnDTO = { code: string; maxUses: number; useCount: number; remaining: number };
export type MuseInviteViewDTO = { accountId: number; email: string; inviteState?: string; ownInvite?: MuseInviteOwnDTO };
export type MuseInviteAttemptDTO = { code: string; ok?: boolean; reason: string };
export type MuseInviteRedeemViewDTO = {
  accountId: number; email: string; tried?: MuseInviteAttemptDTO[]; inviteCode?: string; reason?: string; ownInvite?: MuseInviteOwnDTO;
};

export type MuseRegistrationStartInput = RegistrationTaskOptions & {
  emailProvider: "gmail" | "manual";
  email?: string;
  loginAccountId?: number;
  emailPoolId?: number;
  reviewLogin?: boolean;
  retryProxySid?: boolean;
  autoRebind?: Omit<MuseRebindInput, "accountId" | "proxyProfileId" | "egressNodeId">;
  firstName?: string;
  lastName?: string;
  dateOfBirth?: string;
  identityKey?: string;
  lang?: string;
  region?: string;
};

const decodeOptions = createObjectDecoder<MuseRegistrationOptionsDTO>("muse registration options", {
  emailProviders: isArrayOf(isOneOf("gmail", "manual")),
  defaultRebindEmailProvider: isOneOf("manual", "omnimail", "icloud"),
  inviteCodeCount: isOptional(isNumber),
  batchMaxEmails: isOptional(isNumber),
});

const resultValidator = hasShape({
  existing: isOptional(isBoolean), accountCreated: isOptional(isBoolean),
  email: isString,
  frlAccountId: isOptional(isString),
  vmId: isOptional(isString),
  inviteCode: isOptional(isString),
  ownInviteCode: isOptional(isString),
  ownInviteMaxUses: isOptional(isNumber),
  ownInviteUseCount: isOptional(isNumber),
  ownInviteRemaining: isOptional(isNumber),
  accountId: isOptional(isNumber),
  keptOldEmail: isOptional(isBoolean),
  oldEmail: isOptional(isString),
  newEmail: isOptional(isString),
  boundEmail: isOptional(isString),
});

const promptFields = {
  actions: isOptional(isArrayOf(isString)),
  metaAccounts: isOptional(isArrayOf(hasShape({
    id: isString, profiles: isArrayOf(hasShape({ name: isString, platform: isString })),
  }))),
};

const decodeSession = createObjectDecoder<MuseRegistrationSessionDTO>("muse registration session", {
  ...promptFields,
  bindingReview: isOptional(isBoolean), egressNodeId: isOptional(isNumber),
  startup: isOptional(hasShape({
    dispatchPending: isOptional(isBoolean),
    homeRetryReason: isOptional(isOneOf("timeout", "eof")),
    proxyChecks: isOptional(isArrayOf(hasShape({
      startedAt: isNumber, finishedAt: isOptional(isNumber), name: isOptional(isString),
      exitIp: isOptional(isString), country: isOptional(isString),
      sidChanged: isOptional(isBoolean), errorCode: isOptional(isString),
    }))),
    proxyCheck: isOptional(isBoolean), homeRetryAt: isOptional(isNumber), sidChanged: isOptional(isBoolean),
    startedAt: isNumber, observedAt: isNumber, inboxReadyAt: isOptional(isNumber), homeAt: isOptional(isNumber),
    authReadyAt: isOptional(isNumber), sendingAt: isOptional(isNumber), finishedAt: isOptional(isNumber), sent: isBoolean,
  })),
  ...diagnosticFields, manualReason: isOptional(isString),
  manualFallback: isOptional(isBoolean), registrationResult, sessionId: isString, nextSessionId: isOptional(isString), accountId: isOptional(isNumber),
  mailRoute: isOptional(hasShape({ source: isString, delivery: isString })),
  kind: isOptional(isString),
  state: isString,
  email: isOptional(isString),
  mailbox: isOptional(isString),
  emailProvider: isOptional(isString),
  expiresAt: isString,
  logs: isArrayOf(isString),
  result: isOptional(resultValidator),
  errorMessage: isOptional(isString),
});

const batchItemValidator = hasShape({
  ...promptFields,
  registrationResult, index: isNumber, email: isString, provider: isString, state: isString,
  sessionId: isOptional(isString), result: isOptional(resultValidator),
  ...diagnosticFields, manualReason: isOptional(isString), errorMessage: isOptional(isString),
});
const decodeBatch = createObjectDecoder<MuseBatchDTO>("muse batch", {
  registered: isOptional(isNumber), loggedIn: isOptional(isNumber), unclassified: isOptional(isNumber),
  waitlisted: isOptional(isNumber), verificationRequired: isOptional(isNumber),
  blocked: isOptional(isNumber), waitingAccess: isOptional(isNumber), cancelled: isOptional(isNumber),
  id: isString, state: isString, total: isNumber, completed: isNumber, succeeded: isNumber, failed: isNumber,
  createdAt: isString, updatedAt: isString, items: isArrayOf(batchItemValidator),
});

const poolEntryValidator = hasShape({
  canReview: isOptional(isBoolean), canLogin: isOptional(isBoolean),
  state: isOptional(isString), accountId: isOptional(isNumber), reservedUntil: isOptional(isString),
  retryAt: isOptional(isString), lastVerifiedAt: isOptional(isString), lastError: isOptional(isString),
  id: isNumber, kind: isString, provider: isString, email: isString, domain: isOptional(isString),
  status: isString, usedAt: isOptional(isString), usedFor: isOptional(isString),
  hasCredential: isBoolean, createdAt: isString, updatedAt: isString,
});
const decodePoolList = createObjectDecoder<{ items: MuseEmailPoolEntryDTO[] }>("muse email pool", { items: isArrayOf(poolEntryValidator) });
const decodePoolPage = createPaginatedDecoder<MuseEmailPoolEntryDTO>(poolEntryValidator);
const decodeAvailable = createPaginatedDecoder<{ id: number; email: string }>(hasShape({
  id: (value) => typeof value === "number" && Number.isSafeInteger(value) && value > 0,
  email: isString,
}));
const decodePoolImport = createObjectDecoder<MuseEmailPoolImportResultDTO>("muse email pool import", {
  imported: isNumber, skipped: isNumber, entries: isArrayOf(poolEntryValidator),
});
const decodeReleased = createObjectDecoder<{ released: boolean }>("muse email pool release", { released: isBoolean });
const decodeDeleted = createObjectDecoder<{ deleted: boolean }>("muse email pool delete", { deleted: isBoolean });

export function listMuseEmailPool(kind = "", signal?: AbortSignal): Promise<{ items: MuseEmailPoolEntryDTO[] }> {
  const query = kind ? `?kind=${encodeURIComponent(kind)}` : "";
  return apiRequest(`/api/admin/v1/muse/email-pool${query}`, { signal }, decodePoolList);
}

export function emailPoolPage(kind: "gmail" | "domain", page: number, pageSize: number, search: string, signal: AbortSignal, filter = "", id = "") {
  const query = new URLSearchParams({ kind, page: String(page), pageSize: String(pageSize), search });
  if (filter) query.set("filter", filter);
  if (id) query.set("id", id);
  return apiRequest(`/api/admin/v1/muse/email-pool?${query}`, { signal }, decodePoolPage);
}

export function availableGmail(page: number, search: string, id: string, signal: AbortSignal) {
  const query = new URLSearchParams({ page: String(page), pageSize: "20", search });
  if (id !== "auto") query.set("id", id);
  return apiRequest(`/api/admin/v1/muse/email-pool/available?${query}`, { signal }, decodeAvailable);
}

export function importMuseEmailPool(lines: string[]): Promise<MuseEmailPoolImportResultDTO> {
  return apiRequest("/api/admin/v1/muse/email-pool", { method: "POST", retryAuth: false, body: { lines, summaryOnly: true } }, decodePoolImport);
}

export type ICloudAliasCounts = { available: number; used: number; review: number };
export type ICloudAliasSync = ICloudAliasCounts & { added: number; removed: number };

const aliasCountsShape = { available: isNumber, used: isNumber, review: isNumber };
const decodeAliasCounts = createObjectDecoder<ICloudAliasCounts>("iCloud alias counts", aliasCountsShape);
const decodeAliasSync = createObjectDecoder<ICloudAliasSync>("iCloud alias sync", { ...aliasCountsShape, added: isNumber, removed: isNumber });

export function getICloudAliasCounts(signal?: AbortSignal): Promise<ICloudAliasCounts> {
  return apiRequest("/api/admin/v1/muse/email-pool/icloud", { signal }, decodeAliasCounts);
}

export function syncICloudAliases(): Promise<ICloudAliasSync> {
  return apiRequest("/api/admin/v1/muse/email-pool/icloud/sync", { method: "POST", retryAuth: false }, decodeAliasSync);
}

export function releaseMuseEmailPoolEntry(id: number): Promise<{ released: boolean }> {
  return apiRequest(`/api/admin/v1/muse/email-pool/${id}/release`, { method: "POST", retryAuth: false, body: {} }, decodeReleased);
}

export function deleteMuseEmailPoolEntry(id: number): Promise<{ deleted: boolean }> {
  return apiRequest(`/api/admin/v1/muse/email-pool/${id}`, { method: "DELETE", retryAuth: false }, decodeDeleted);
}

const decodeGmailOAuthStart = createObjectDecoder<{ authorizeUrl: string }>("gmail oauth start", { authorizeUrl: isString });
const decodeGmailOAuthEntry = createValidatedDecoder<MuseEmailPoolEntryDTO>("gmail oauth entry", poolEntryValidator);

export function startGmailOAuth(): Promise<{ authorizeUrl: string }> {
  return apiRequest("/api/admin/v1/muse/email-pool/oauth/gmail/start", { method: "POST", retryAuth: false, body: { manualCallback: true } }, decodeGmailOAuthStart);
}

export function completeGmailOAuth(callbackUrl: string): Promise<MuseEmailPoolEntryDTO> {
  return apiRequest("/api/admin/v1/muse/email-pool/oauth/gmail/complete", { method: "POST", retryAuth: false, body: { callbackUrl } }, decodeGmailOAuthEntry);
}

async function startTask<T>(scope: string, path: string, body: object, decode: ApiDecoder<T>) {
  const request = beginStart(scope);
  try {
    const result = await apiRequest(path, {
      method: "POST", retryAuth: false, body, headers: { "Idempotency-Key": request.key },
    }, decode);
    request.finish();
    return result;
  } catch (error) {
    // Keep the token on lost, malformed, or still-pending responses.
    if (error instanceof ApiError && error.status >= 400 && error.status < 500 && error.code !== "museStartPending") {
      request.finish();
    }
    throw error;
  }
}

export function startMuseBatch(input: MuseBatchInput): Promise<MuseBatchDTO> {
  return startTask("batch", "/api/admin/v1/muse/batches", input, decodeBatch);
}

export function getMuseBatch(batchId: string, signal?: AbortSignal): Promise<MuseBatchDTO> {
  return apiRequest(`/api/admin/v1/muse/batches/${encodeURIComponent(batchId)}`, { signal }, decodeBatch);
}

export function cancelMuseBatch(batchId: string): Promise<MuseBatchDTO> {
  return apiRequest(`/api/admin/v1/muse/batches/${encodeURIComponent(batchId)}`, { method: "DELETE", retryAuth: false }, decodeBatch);
}

export function getMuseRegistrationOptions(): Promise<MuseRegistrationOptionsDTO> {
  return apiRequest("/api/admin/v1/muse/registrations/options", {}, decodeOptions);
}

const decodeDomains = createObjectDecoder<{ domains: string[]; defaultDomain: string }>("OmniMail domains", {
  domains: isArrayOf(isString), defaultDomain: isString,
});

type DomainRoute = { proxyProfileId?: string; accountId?: string; egressNodeId?: string };

export function listOmniMailDomains(signal?: AbortSignal, route: DomainRoute = {}) {
  const query = new URLSearchParams();
  for (const [key, value] of Object.entries(route)) if (value) query.set(key, value);
  return apiRequest("/api/admin/v1/muse/registrations/omnimail-domains" + (query.size ? "?" + query : ""), { signal }, decodeDomains);
}

export function useOmniMailDomains(enabled: boolean, route: DomainRoute = {}) {
  return useQuery({
    queryKey: ["muse-registration-options", "omnimail-domains", route],
    queryFn: ({ signal }) => listOmniMailDomains(signal, route),
    enabled, staleTime: 30_000, retry: false,
  });
}

export function startMuseRegistration(input: MuseRegistrationStartInput): Promise<MuseRegistrationSessionDTO> {
  return startTask("register", "/api/admin/v1/muse/registrations", { ...input, asyncStart: true }, decodeSession);
}

export function startMuseRebind(input: MuseRebindInput): Promise<MuseRegistrationSessionDTO> {
  return startTask("rebind:" + input.accountId, "/api/admin/v1/muse/registrations/rebind", { ...input, asyncStart: true }, decodeSession);
}

export type MuseBinding = {
  localEmail: string;
  localConfirmed: boolean;
  emails: { email: string; confirmed: boolean }[];
};
const decodeBinding = createObjectDecoder<MuseBinding>("Muse email binding", {
  localEmail: isString, localConfirmed: isBoolean, emails: isArrayOf(hasShape({ email: isString, confirmed: isBoolean })),
});

export function checkMuseBinding(accountId: string, signal: AbortSignal, nodeId?: string) {
  return apiRequest(`/api/admin/v1/muse/accounts/${encodeURIComponent(accountId)}/binding` + (nodeId ? "?egressNodeId=" + encodeURIComponent(nodeId) : ""), { signal }, decodeBinding);
}

export function syncMuseBinding(accountId: string, localEmail: string, newEmail: string, nodeId?: string) {
  return apiRequest(`/api/admin/v1/muse/accounts/${encodeURIComponent(accountId)}/binding/sync`, {
    method: "POST", retryAuth: false, body: { localEmail, newEmail, egressNodeId: nodeId ? Number(nodeId) : undefined },
  }, decodeBinding);
}

const ownInviteValidator = hasShape({ code: isString, maxUses: isNumber, useCount: isNumber, remaining: isNumber });
const decodeInviteView = createObjectDecoder<MuseInviteViewDTO>("muse account invite", {
  accountId: isNumber, email: isString, inviteState: isOptional(isString), ownInvite: isOptional(ownInviteValidator),
});
const inviteAttemptValidator = hasShape({ code: isString, ok: isOptional(isBoolean), reason: isString });
const decodeInviteRedeemView = createObjectDecoder<MuseInviteRedeemViewDTO>("muse account invite redeem", {
  accountId: isNumber, email: isString, tried: isOptional(isArrayOf(inviteAttemptValidator)),
  inviteCode: isOptional(isString), reason: isOptional(isString), ownInvite: isOptional(ownInviteValidator),
});

export function startMuseLogin(input: MuseLoginInput): Promise<MuseRegistrationSessionDTO> {
  return startTask("accountId" in input ? "account:" + input.accountId : "login", "/api/admin/v1/muse/logins", { ...input, asyncStart: true }, decodeSession);
}

export function getMuseLogin(sessionId: string, signal?: AbortSignal): Promise<MuseRegistrationSessionDTO> {
  return apiRequest(`/api/admin/v1/muse/logins/${encodeURIComponent(sessionId)}`, { signal }, decodeSession);
}

export function submitMuseLoginOTP(sessionId: string, code: string): Promise<MuseRegistrationSessionDTO> {
  return apiRequest(`/api/admin/v1/muse/logins/${encodeURIComponent(sessionId)}/otp`, { method: "POST", retryAuth: false, body: { code } }, decodeSession);
}

export function resendMuseLoginOTP(sessionId: string): Promise<MuseRegistrationSessionDTO> {
  return apiRequest(`/api/admin/v1/muse/logins/${encodeURIComponent(sessionId)}/resend`, { method: "POST", retryAuth: false, body: {} }, decodeSession);
}

export function cancelMuseLogin(sessionId: string): Promise<MuseRegistrationSessionDTO> {
  return apiRequest(`/api/admin/v1/muse/logins/${encodeURIComponent(sessionId)}`, { method: "DELETE", retryAuth: false }, decodeSession);
}

export function getMuseAccountInvite(accountId: string): Promise<MuseInviteViewDTO> {
  return apiRequest(`/api/admin/v1/muse/accounts/${encodeURIComponent(accountId)}/invite`, {}, decodeInviteView);
}

export function redeemMuseAccountInvite(accountId: string, codes: string[]): Promise<MuseInviteRedeemViewDTO> {
  return apiRequest(`/api/admin/v1/muse/accounts/${encodeURIComponent(accountId)}/invite/redeem`, { method: "POST", retryAuth: false, body: { codes } }, decodeInviteRedeemView);
}

export function getMuseRegistration(sessionId: string, signal?: AbortSignal): Promise<MuseRegistrationSessionDTO> {
  return apiRequest(`/api/admin/v1/muse/registrations/${encodeURIComponent(sessionId)}`, { signal }, decodeSession);
}

export function submitMuseRegistrationOTP(sessionId: string, code: string): Promise<MuseRegistrationSessionDTO> {
  return apiRequest(`/api/admin/v1/muse/registrations/${encodeURIComponent(sessionId)}/otp`, { method: "POST", retryAuth: false, body: { code } }, decodeSession);
}

export function selectMuseAccount(sessionId: string, login: boolean, metaAccountId: string) {
  const group = login ? "logins" : "registrations";
  return apiRequest(`/api/admin/v1/muse/${group}/${encodeURIComponent(sessionId)}/select-account`, {
    method: "POST", retryAuth: false, body: { metaAccountId },
  }, decodeSession);
}

export function continueMuseRegistrationLogin(sessionId: string): Promise<MuseRegistrationSessionDTO> {
  return apiRequest(`/api/admin/v1/muse/registrations/${encodeURIComponent(sessionId)}/login`, { method: "POST", retryAuth: false, body: {} }, decodeSession);
}

export function resendMuseRegistrationOTP(sessionId: string): Promise<MuseRegistrationSessionDTO> {
  return apiRequest(`/api/admin/v1/muse/registrations/${encodeURIComponent(sessionId)}/resend`, { method: "POST", retryAuth: false, body: {} }, decodeSession);
}

export function cancelMuseRegistration(sessionId: string): Promise<MuseRegistrationSessionDTO> {
  return apiRequest(`/api/admin/v1/muse/registrations/${encodeURIComponent(sessionId)}`, { method: "DELETE", retryAuth: false }, decodeSession);
}

export type RecentTask = { id: string; type: "register" | "login" | "batch" | "rebind"; createdAt: string; finished: boolean };
const decodeRecent = createObjectDecoder<{ items: RecentTask[] }>("recent tasks", {
  items: isArrayOf(hasShape({ id: isString, type: isOneOf("register", "login", "batch", "rebind"), createdAt: isString, finished: isBoolean })),
});

export function getRecentTasks({ signal }: { signal: AbortSignal }) {
  return apiRequest("/api/admin/v1/muse/registrations/recent", { signal }, decodeRecent);
}

const decodeDisabled = createObjectDecoder<{ disabled: boolean }>("mailbox state", { disabled: isBoolean });
export function toggleMailbox({ id, disabled }: { id: number; disabled: boolean }) {
  return apiRequest(`/api/admin/v1/muse/email-pool/${id}/disabled`, { method: "PUT", retryAuth: false, body: { disabled } }, decodeDisabled);
}

const outcomes = ["PRODUCT", "AGE_CHECKPOINT", "WAITLIST", "BLOCKED", "FAIL"] as const;
export type RegistrationOutcome = typeof outcomes[number];
export type RegistrationStatsGroup = {
  id: string;
  name: string;
  successes: number;
  successRate: number;
  results: { outcome: RegistrationOutcome; finishedAt: string }[];
};

export type RegistrationTotals = {
  total: number; successes: number; unsuccessful: number; failures: number;
  checkpoints: number; blocked?: number; waitlisted: number; successRate: number;
};

const decodeStats = createObjectDecoder<{ groups: RegistrationStatsGroup[]; totals: RegistrationTotals }>("Muse registration statistics", {
  totals: hasShape({
    total: isNumber, successes: isNumber, unsuccessful: isNumber, failures: isNumber,
    checkpoints: isNumber, blocked: isOptional(isNumber), waitlisted: isNumber, successRate: isNumber,
  }),
  groups: isArrayOf(hasShape({
    id: isString, name: isString, successes: isNumber, successRate: isNumber,
    results: isArrayOf(hasShape({ outcome: isOneOf(...outcomes), finishedAt: isString })),
  })),
});

export function getRegistrationStats({ signal }: { signal: AbortSignal }) {
  return apiRequest("/api/admin/v1/muse/registrations/stats", { signal }, decodeStats);
}

export const recordStates = ["queued", "running", ...registrationResults] as const;
export type RecordStatus = typeof recordStates[number];
export type RegistrationRecord = MuseDiagnostic & {
  id: string;
  email: string;
  target?: string;
  proxy: string;
  batch: boolean;
  loginOnly?: boolean;
  verificationKind?: string;
  accountId?: string;
  status: RecordStatus;
  result?: RegistrationResult;
  lastStep: string;
  errorMessage?: string;
  createdAt: string;
  finishedAt?: string;
  timeline?: { step: string; at: string; reason?: string; fromProxy?: string; toProxy?: string; exitIp?: string; country?: string; phases?: ConnectionPhase[] }[];
};

const validRecord = hasShape({
  id: isString, email: isString, proxy: isString, batch: isBoolean, loginOnly: isOptional(isBoolean), target: isOptional(isString), accountId: isOptional(isString),
  status: isOneOf(...recordStates), result: registrationResult, lastStep: isString, ...diagnosticFields, errorMessage: isOptional(isString),
  createdAt: isString, finishedAt: isOptional(isString), timeline: isOptional(isArrayOf(hasShape({ step: isString, at: isString, reason: isOptional(isString), fromProxy: isOptional(isString), toProxy: isOptional(isString), exitIp: isOptional(isString), country: isOptional(isString), phases: isOptional(isConnectionPhases) }))),
});
const decodeRecords = createPaginatedDecoder<RegistrationRecord>(validRecord);
const decodeRecord = createValidatedDecoder<RegistrationRecord>("registration record", validRecord);
const decodeCleared = createObjectDecoder<{ deleted: number }>("clear records", { deleted: isNumber });
const recordsPath = "/api/admin/v1/muse/registrations/records";

export function listRegistrationRecords(status: string, page: number, pageSize: number, signal: AbortSignal) {
  const query = new URLSearchParams({ status, page: String(page), pageSize: String(pageSize) });
  return apiRequest(`${recordsPath}?${query}`, { signal }, decodeRecords);
}

export function getRegistrationRecord(id: string, signal: AbortSignal) {
  return apiRequest(`${recordsPath}/${encodeURIComponent(id)}`, { signal }, decodeRecord);
}

export function clearRegistrationRecords() {
  return apiRequest(`${recordsPath}/finished`, { method: "DELETE", retryAuth: false }, decodeCleared);
}
