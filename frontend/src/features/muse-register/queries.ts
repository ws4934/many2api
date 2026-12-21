import { availableGmail } from "./muse-register-api";

// Do not queue sensitive submissions offline or replay them automatically.
export const privateMutation = { gcTime: 0, retry: false, networkMode: "always" } as const;
export function availableGmailQuery(page = 1, search = "", id = "auto") {
  return {
    queryKey: ["muse-email-pool", "available", page, search, id],
    queryFn: ({ signal }: { signal: AbortSignal }) => availableGmail(page, search, id, signal),
    gcTime: 0, staleTime: 0, retry: false,
  };
}

export function stateLabel(state: string, t: (key: string) => string): string {
  const key = `museRegister.states.${state}`;
  const label = t(key);
  return label === key ? state : label;
}
