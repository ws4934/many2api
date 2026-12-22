import { availableGmail, emailPoolPage } from "./muse-register-api";

// Do not queue sensitive submissions offline or replay them automatically.
export const privateMutation = { gcTime: 0, retry: false, networkMode: "always" } as const;
export function availableGmailQuery(page = 1, search = "", id = "auto") {
  return {
    queryKey: ["muse-email-pool", "available", page, search, id],
    queryFn: ({ signal }: { signal: AbortSignal }) => availableGmail(page, search, id, signal),
    gcTime: 0, staleTime: 0, retry: false,
  };
}

export function gmailPoolQuery(page: number, pageSize: number, search: string, filter: string, id = "") {
  return {
    queryKey: ["muse-email-pool", "gmail", page, pageSize, search, filter, id],
    queryFn: ({ signal }: { signal: AbortSignal }) => emailPoolPage("gmail", page, pageSize, search, signal, filter, id),
    gcTime: 0, staleTime: 0, retry: false,
  };
}

export function stateLabel(state: string, t: (key: string) => string): string {
  const key = `museRegister.states.${state}`;
  const label = t(key);
  return label === key ? state : label;
}
