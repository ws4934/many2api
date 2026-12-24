import { apiRequest } from "@/shared/api/client";
import { createObjectDecoder, decodeBooleanResult, hasShape, isArrayOf, isBoolean, isNumber, isOptional, isString } from "@/shared/api/decoder";

export type ChatGPTRegistrationOptions = {
  emailProviders: string[];
  defaultEmailProvider: string;
  omniMailConfigured: boolean;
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
  firstName?: string;
  lastName?: string;
  birthDate?: string;
};

const viewShape = {
  id: isString,
  state: isString,
  step: isString,
  email: isOptional(isString),
  emailProvider: isOptional(isString),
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

export function getChatGPTRegistration(id: string): Promise<ChatGPTRegistrationView> {
  return apiRequest(`/api/admin/v1/chatgpt/registrations/${encodeURIComponent(id)}`, {}, decodeView);
}

export function cancelChatGPTRegistration(id: string): Promise<{ cancelled: boolean }> {
  return apiRequest(`/api/admin/v1/chatgpt/registrations/${encodeURIComponent(id)}`, { method: "DELETE" }, decodeBooleanResult<{ cancelled: boolean }>("cancelled"));
}

export function submitChatGPTRegistrationOTP(id: string, code: string): Promise<{ submitted: boolean }> {
  return apiRequest(`/api/admin/v1/chatgpt/registrations/${encodeURIComponent(id)}/otp`, { method: "POST", body: { code } }, decodeBooleanResult<{ submitted: boolean }>("submitted"));
}
