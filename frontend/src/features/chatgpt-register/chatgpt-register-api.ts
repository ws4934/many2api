import { apiRequest } from "@/shared/api/client";
import { createObjectDecoder, decodeBooleanResult, hasShape, isArrayOf, isBoolean, isNumber, isOptional, isString } from "@/shared/api/decoder";

export type ChatGPTRegistrationOptions = {
  emailProviders: string[];
  defaultEmailProvider: string;
  omniMailConfigured: boolean;
  iCloudConfigured: boolean;
  otpTimeoutSeconds: number;
  sessionTTLSeconds: number;
  maxConcurrent: number;
};

export type ChatGPTRegistrationView = {
  id: string;
  state: string;
  step: string;
  email?: string;
  emailProvider?: string;
  batchId?: string;
  batchIndex?: number;
  accountId?: number;
  userId?: string;
  plan?: string;
  error?: string;
  logs: string[];
  createdAt: string;
  updatedAt: string;
};

export type ChatGPTRegistrationInput = {
  emailProvider: string;
  email?: string;
  domain?: string;
  mailbox?: string;
  proxyProfileId?: string;
  loginExisting?: boolean;
  firstName?: string;
  lastName?: string;
  birthDate?: string;
  count?: number;
};

export type ChatGPTBatchView = {
  id: string;
  state: string;
  total: number;
  pending: number;
  running: number;
  succeeded: number;
  failed: number;
  cancelled: number;
  auto: boolean;
  createdAt: string;
  updatedAt: string;
  items: ChatGPTRegistrationView[];
};

export type ChatGPTAutoReplenishSettings = {
  enabled: boolean;
  targetAvailable: number;
  batchSize: number;
  intervalSeconds: number;
  emailProvider: string;
  proxyProfileId?: string;
  domain?: string;
  loginExisting?: boolean;
  basis?: "accounts" | "image_quota";
  targetImageQuota?: number;
  imageQuotaPerAccount?: number;
};

export type ChatGPTAutoReplenishStatus = {
  settings: ChatGPTAutoReplenishSettings;
  available: number;
  total: number;
  active: number;
  lastCheckAt?: string;
  lastAction?: string;
  lastError?: string;
  imageQuotaRemaining?: number;
  imageQuotaAccounts?: number;
  imageQuotaWithQuota?: number;
};

const viewShape = {
  id: isString,
  state: isString,
  step: isString,
  email: isOptional(isString),
  emailProvider: isOptional(isString),
  batchId: isOptional(isString),
  batchIndex: isOptional(isNumber),
  accountId: isOptional(isNumber),
  userId: isOptional(isString),
  plan: isOptional(isString),
  error: isOptional(isString),
  logs: isArrayOf(isString),
  createdAt: isString,
  updatedAt: isString,
};

const decodeView = createObjectDecoder<ChatGPTRegistrationView>("ChatGPT registration", viewShape);

export function getChatGPTRegistrationOptions(): Promise<ChatGPTRegistrationOptions> {
  return apiRequest("/api/admin/v1/chatgpt/registrations/options", {}, createObjectDecoder<ChatGPTRegistrationOptions>("ChatGPT registration options", {
    emailProviders: isArrayOf(isString),
    defaultEmailProvider: isString,
    omniMailConfigured: isBoolean,
    iCloudConfigured: isBoolean,
    otpTimeoutSeconds: isNumber,
    sessionTTLSeconds: isNumber,
    maxConcurrent: isNumber,
  }));
}

export function listChatGPTRegistrations(): Promise<{ items: ChatGPTRegistrationView[] }> {
  return apiRequest("/api/admin/v1/chatgpt/registrations", {}, createObjectDecoder("ChatGPT registrations", { items: isArrayOf(hasShape(viewShape)) }));
}

export function startChatGPTRegistration(input: ChatGPTRegistrationInput): Promise<ChatGPTRegistrationView> {
  return apiRequest("/api/admin/v1/chatgpt/registrations", { method: "POST", body: input }, decodeView);
}

export type ChatGPTReloginInput = {
  accountId: string;
  emailProvider?: string;
  proxyProfileId?: string;
};

export function startChatGPTRelogin(input: ChatGPTReloginInput): Promise<ChatGPTRegistrationView> {
  return apiRequest("/api/admin/v1/chatgpt/registrations/relogin", { method: "POST", body: input }, decodeView);
}

export function getChatGPTRegistration(id: string): Promise<ChatGPTRegistrationView> {
  return apiRequest(`/api/admin/v1/chatgpt/registrations/${encodeURIComponent(id)}`, {}, decodeView);
}

export function cancelChatGPTRegistration(id: string): Promise<{ cancelled: boolean }> {
  return apiRequest(`/api/admin/v1/chatgpt/registrations/${encodeURIComponent(id)}`, { method: "DELETE" }, decodeBooleanResult<{ cancelled: boolean }>("cancelled"));
}

export function submitChatGPTRegistrationOTP(id: string, code: string): Promise<{ submitted: boolean }> {
  return apiRequest(`/api/admin/v1/chatgpt/registrations/${encodeURIComponent(id)}/otp`, { method: "POST", body: { code } }, decodeBooleanResult<{ submitted: boolean }>("submitted"));
}

const batchShape = {
  id: isString,
  state: isString,
  total: isNumber,
  pending: isNumber,
  running: isNumber,
  succeeded: isNumber,
  failed: isNumber,
  cancelled: isNumber,
  auto: isBoolean,
  createdAt: isString,
  updatedAt: isString,
  items: isArrayOf(hasShape(viewShape)),
};
const decodeBatch = createObjectDecoder<ChatGPTBatchView>("ChatGPT registration batch", batchShape);

export function startChatGPTBatch(input: ChatGPTRegistrationInput): Promise<ChatGPTBatchView> {
  return apiRequest("/api/admin/v1/chatgpt/registrations/batches", { method: "POST", body: input }, decodeBatch);
}

export function listChatGPTBatches(): Promise<{ items: ChatGPTBatchView[] }> {
  return apiRequest("/api/admin/v1/chatgpt/registrations/batches", {}, createObjectDecoder("ChatGPT registration batches", { items: isArrayOf(hasShape(batchShape)) }));
}

export function getChatGPTBatch(id: string): Promise<ChatGPTBatchView> {
  return apiRequest(`/api/admin/v1/chatgpt/registrations/batches/${encodeURIComponent(id)}`, {}, decodeBatch);
}

export function cancelChatGPTBatch(id: string): Promise<{ cancelled: boolean }> {
  return apiRequest(`/api/admin/v1/chatgpt/registrations/batches/${encodeURIComponent(id)}`, { method: "DELETE" }, decodeBooleanResult<{ cancelled: boolean }>("cancelled"));
}

const autoSettingsShape = {
  enabled: isBoolean,
  targetAvailable: isNumber,
  batchSize: isNumber,
  intervalSeconds: isNumber,
  emailProvider: isString,
  proxyProfileId: isOptional(isString),
  domain: isOptional(isString),
  loginExisting: isOptional(isBoolean),
  basis: isOptional(isString),
  targetImageQuota: isOptional(isNumber),
  imageQuotaPerAccount: isOptional(isNumber),
};

export function getChatGPTAutoReplenish(): Promise<ChatGPTAutoReplenishStatus> {
  return apiRequest("/api/admin/v1/chatgpt/registrations/auto-replenish", {}, createObjectDecoder<ChatGPTAutoReplenishStatus>("ChatGPT auto replenish", {
    settings: hasShape(autoSettingsShape),
    available: isNumber,
    total: isNumber,
    active: isNumber,
    lastCheckAt: isOptional(isString),
    lastAction: isOptional(isString),
    lastError: isOptional(isString),
    imageQuotaRemaining: isOptional(isNumber),
    imageQuotaAccounts: isOptional(isNumber),
    imageQuotaWithQuota: isOptional(isNumber),
  }));
}

export function updateChatGPTAutoReplenish(input: ChatGPTAutoReplenishSettings): Promise<ChatGPTAutoReplenishStatus> {
  return apiRequest("/api/admin/v1/chatgpt/registrations/auto-replenish", { method: "PUT", body: input }, createObjectDecoder<ChatGPTAutoReplenishStatus>("ChatGPT auto replenish", {
    settings: hasShape(autoSettingsShape),
    available: isNumber,
    total: isNumber,
    active: isNumber,
    lastCheckAt: isOptional(isString),
    lastAction: isOptional(isString),
    lastError: isOptional(isString),
    imageQuotaRemaining: isOptional(isNumber),
    imageQuotaAccounts: isOptional(isNumber),
    imageQuotaWithQuota: isOptional(isNumber),
  }));
}

export function clearChatGPTRecords(): Promise<{ deleted: number }> {
  return apiRequest("/api/admin/v1/chatgpt/registrations/records/finished", { method: "DELETE", retryAuth: false }, createObjectDecoder<{ deleted: number }>("clear ChatGPT records", { deleted: isNumber }));
}
