import { useQuery, useQueryClient, type QueryClient } from "@tanstack/react-query";
import { useEffect, useReducer, type Dispatch } from "react";
import { ApiError } from "@/shared/api/client";
import { getMuseBatch, getMuseLogin, getMuseRegistration, type MuseBatchDTO, type MuseRegistrationSessionDTO } from "./muse-register-api";
import type { modes, parseRegistrationView } from "./registration-view";
import { isSlot, restoreSlots, updateSlots, type Slot, type SlotUpdate, type TaskTab } from "./task-slots";

const terminal = new Set(["done", "failed", "blocked", "cancelled"]);
const sessionKey = (id: string | null) => ["muse-registration", id];
const batchKey = (id: string | null) => ["muse-batch", id];

function unavailable(error: unknown) {
  return error instanceof ApiError && [401, 403, 404, 410].includes(error.status);
}

function invalidateResults(client: QueryClient, accounts: boolean) {
  for (const key of ["muse-email-pool", "muse-registration-records", "muse-registration-stats"]) {
    void client.invalidateQueries({ queryKey: [key] });
  }
  if (accounts) void client.invalidateQueries({ queryKey: ["accounts"] });
}

export function cacheSession(client: QueryClient, data: MuseRegistrationSessionDTO, create = false) {
  const queryKey = sessionKey(data.sessionId);
  // A late poll cannot undo an action. A late action cannot recreate a
  // session that was removed by navigation.
  const current = client.getQueryData<MuseRegistrationSessionDTO>(queryKey);
  if (current && terminal.has(current.state) && !terminal.has(data.state)) return;
  void client.cancelQueries({ queryKey, exact: true });
  if (create) client.setQueryData(queryKey, data);
  else client.setQueriesData({ queryKey, exact: true }, data);
}

export function useTaskSession(slot: Slot, id: string | null, observe?: Dispatch<SlotUpdate>) {
  const client = useQueryClient();
  // setQueryData may have seeded this session with the client's default
  // cache lifetime before the first observer was mounted.
  useEffect(() => () => {
    if (id) client.removeQueries({ queryKey: sessionKey(id), exact: true, type: "inactive" });
  }, [client, id]);

  const query = useQuery({
    queryKey: sessionKey(id),
    queryFn: ({ signal }) => (slot === "login" ? getMuseLogin : getMuseRegistration)(id!, signal),
    gcTime: 0, retry: false,
    enabled: ({ state }) => !!id && !state.error && !terminal.has(state.data?.state ?? ""),
    refetchInterval: ({ state }) => {
      if (state.error || terminal.has(state.data?.state ?? "")) return false;
      return ["starting", "sending_otp"].includes(state.data?.state ?? "") ? 750 : 1500;
    },
  });
  const data = !query.isError && query.data?.sessionId === id ? query.data : undefined;
  const { state, accountId, kind, nextSessionId } = data ?? {};
  useEffect(() => {
    if (id && state) observe?.({ type: "observe", slot, id, kind, accountId, childId: nextSessionId });
  }, [id, state, observe, slot, kind, accountId, nextSessionId]);
  useEffect(() => {
    if (state && terminal.has(state)) invalidateResults(client, !!accountId);
  }, [id, state, accountId, client]);

  const expired = unavailable(query.error);
  return {
    query, expired,
    active: !!id && !expired && !terminal.has(state ?? ""),
    session: !kind || kind === slot ? data : undefined,
  };
}

export function useTaskTracking(saved: ReturnType<typeof parseRegistrationView>, mode: typeof modes[number], accountId: string | null) {
  const client = useQueryClient();
  const [ids, dispatch] = useReducer(updateSlots, saved, (view) => restoreSlots(view, accountId));
  const registration = useTaskSession("register", ids.register, dispatch);
  const login = useTaskSession("login", ids.login, dispatch);
  const binding = useTaskSession("rebind", ids.rebind, dispatch);
  const current = mode === "login" ? login : mode === "rebind" ? binding : registration;

  const batchQuery = useQuery({
    queryKey: batchKey(ids.batch), gcTime: 0,
    queryFn: ({ signal }) => getMuseBatch(ids.batch!, signal),
    enabled: ({ state }) => !!ids.batch && !unavailable(state.error) && !terminal.has(state.data?.state ?? ""),
    retry: (count, error) => count < 2 && !unavailable(error),
    refetchInterval: ({ state }) => {
      if (state.error) return unavailable(state.error) ? false : 5000;
      return terminal.has(state.data?.state ?? "") ? false : 1500;
    },
  });
  const batchId = unavailable(batchQuery.error) ? null : ids.batch;
  const batch = batchId ? batchQuery.data ?? null : null;
  useEffect(() => {
    if (batch?.state && (batch.completed || terminal.has(batch.state))) invalidateResults(client, true);
  }, [batchId, batch?.state, batch?.completed, client]);

  function select(slot: TaskTab, id: string | null, accountId?: string) {
    dispatch({ type: "select", slot, id, accountId });
  }

  function showSession(data: MuseRegistrationSessionDTO, fallback: Slot) {
    cacheSession(client, data, true);
    select(data.kind && isSlot(data.kind) ? data.kind : fallback, data.sessionId, data.accountId?.toString());
  }

  function showBatch(data: MuseBatchDTO) {
    const queryKey = batchKey(data.id);
    void client.cancelQueries({ queryKey, exact: true });
    client.setQueryData(queryKey, data);
    select("batch", data.id);
  }

  function openRecent(slot: TaskTab, id: string) {
    select(slot, id);
    const queryKey = slot === "batch" ? batchKey(id) : sessionKey(id);
    void client.resetQueries({ queryKey, exact: true });
  }

  return {
    select, showSession, showBatch, openRecent,
    session: isSlot(mode) ? current.session : undefined,
    sessionQuery: current.query, expired: current.expired,
    // Pool actions open registration reviews, not login or rebind tasks.
    active: mode === "batch" ? !!batchId && !terminal.has(batch?.state ?? "") : current.active,
    bindingBusy: binding.active, rebindAccountId: ids.accountId,
    batch, batchId, batchQuery,
    references: {
      sessionId: registration.expired ? null : ids.register,
      loginSessionId: login.expired ? null : ids.login,
      rebindSessionId: binding.expired ? null : ids.rebind,
      seenChildId: ids.seenChildId, batchId,
    },
  };
}
