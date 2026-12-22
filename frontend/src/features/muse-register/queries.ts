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

// A new local row can also come from an existing upstream login.
export function resultLabelKey(result: string, existing?: boolean, verification?: string): string {
  if (result === "checkpoint" && verification && verification !== "unknown" && verification !== "other") {
    return "museRegister.verification." + verification;
  }
  if (result !== "success") return "museRegister.records.status." + result;
  if (existing === undefined) return "museRegister.outcomes.unclassified";
  return existing ? "museRegister.outcomes.loggedIn" : "museRegister.outcomes.registered";
}
