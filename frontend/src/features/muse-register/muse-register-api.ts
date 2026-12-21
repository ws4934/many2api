import { apiRequest } from "@/shared/api/client";
import { createObjectDecoder, hasShape, isArrayOf, isNumber, isOptional, isString } from "@/shared/api/decoder";

export type MuseRegistrationOptionsDTO = {
  emailProviders: string[];
  defaultEmailProvider: string;
};

export type MuseRegistrationResultDTO = {
  email: string;
  frlAccountId?: string;
  vmId?: string;
  inviteCode?: string;
  ownInviteCode?: string;
  ownInviteMaxUses?: number;
  ownInviteUseCount?: number;
  ownInviteRemaining?: number;
  accountId?: number;
  oldEmail?: string;
  newEmail?: string;
  boundEmail?: string;
};

export type MuseRegistrationSessionDTO = {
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
  accountId: number;
  newEmail?: string;
  emailProvider?: string;
  mailbox?: string;
  country?: string;
  lang?: string;
  region?: string;
  egressNodeId?: number;
};

export type MuseRegistrationStartInput = {
  email?: string;
  emailProvider?: string;
  mailbox?: string;
  inviteCodes?: string[];
  firstName?: string;
  lastName?: string;
  dateOfBirth?: string;
  egressNodeId?: number;
  identityKey?: string;
  lang?: string;
  region?: string;
};

const decodeOptions = createObjectDecoder<MuseRegistrationOptionsDTO>("muse registration options", {
  emailProviders: isArrayOf(isString),
  defaultEmailProvider: isString,
});

const resultValidator = hasShape({
  email: isString,
  frlAccountId: isOptional(isString),
  vmId: isOptional(isString),
  inviteCode: isOptional(isString),
  ownInviteCode: isOptional(isString),
  ownInviteMaxUses: isOptional(isNumber),
  ownInviteUseCount: isOptional(isNumber),
  ownInviteRemaining: isOptional(isNumber),
  accountId: isOptional(isNumber),
  oldEmail: isOptional(isString),
  newEmail: isOptional(isString),
  boundEmail: isOptional(isString),
});

const decodeSession = createObjectDecoder<MuseRegistrationSessionDTO>("muse registration session", {
  sessionId: isString,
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

export function getMuseRegistrationOptions(): Promise<MuseRegistrationOptionsDTO> {
  return apiRequest("/api/admin/v1/muse/registrations/options", {}, decodeOptions);
}

export function startMuseRegistration(input: MuseRegistrationStartInput): Promise<MuseRegistrationSessionDTO> {
  return apiRequest("/api/admin/v1/muse/registrations", { method: "POST", retryAuth: false, body: input }, decodeSession);
}

export function startMuseRebind(input: MuseRebindInput): Promise<MuseRegistrationSessionDTO> {
  return apiRequest("/api/admin/v1/muse/registrations/rebind", { method: "POST", retryAuth: false, body: input }, decodeSession);
}

export function getMuseRegistration(sessionId: string, signal?: AbortSignal): Promise<MuseRegistrationSessionDTO> {
  return apiRequest(`/api/admin/v1/muse/registrations/${encodeURIComponent(sessionId)}`, { signal }, decodeSession);
}

export function submitMuseRegistrationOTP(sessionId: string, code: string): Promise<MuseRegistrationSessionDTO> {
  return apiRequest(`/api/admin/v1/muse/registrations/${encodeURIComponent(sessionId)}/otp`, { method: "POST", retryAuth: false, body: { code } }, decodeSession);
}

export function resendMuseRegistrationOTP(sessionId: string): Promise<MuseRegistrationSessionDTO> {
  return apiRequest(`/api/admin/v1/muse/registrations/${encodeURIComponent(sessionId)}/resend`, { method: "POST", retryAuth: false, body: {} }, decodeSession);
}

export function cancelMuseRegistration(sessionId: string): Promise<MuseRegistrationSessionDTO> {
  return apiRequest(`/api/admin/v1/muse/registrations/${encodeURIComponent(sessionId)}`, { method: "DELETE", retryAuth: false }, decodeSession);
}
