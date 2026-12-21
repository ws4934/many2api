import { listMuseEmailPool } from "@/features/muse-register/muse-register-api";

// Do not queue sensitive submissions offline or replay them automatically.
export const privateMutation = { gcTime: 0, retry: false, networkMode: "always" } as const;
export const gmailPoolQuery = {
  queryKey: ["muse-email-pool", "gmail"],
  queryFn: ({ signal }: { signal: AbortSignal }) => listMuseEmailPool("gmail", signal),
  gcTime: 0,
  staleTime: 0,
  refetchOnWindowFocus: true,
  refetchInterval: ({ state }: { state: { data?: Awaited<ReturnType<typeof listMuseEmailPool>> } }) => {
    const waiting = state.data?.items.some((entry) => entry.state === "reserved" || entry.state === "cooldown");
    return waiting ? 15_000 : false;
  },
};

export function stateLabel(state: string, t: (key: string) => string): string {
  const key = `museRegister.states.${state}`;
  const label = t(key);
  return label === key ? state : label;
}
