import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { AlertCircle, RefreshCw, Send, UserPlus, XCircle } from "lucide-react";
import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { useSearchParams } from "react-router-dom";
import { toast } from "sonner";
import { ConnectionPhases } from "@/shared/components/connection-phases";
import { useAuth } from "@/shared/auth/use-auth";
import { preferredOption, readPreference, writePreference } from "@/shared/lib/admin-preferences";
import { modes, parseRegistrationView, serializeRegistrationView } from "./registration-view";
import { ApiError } from "@/shared/api/client";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Spinner } from "@/components/ui/spinner";
import { Switch } from "@/components/ui/switch";
import { Textarea } from "@/components/ui/textarea";
import { Tabs, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { RebindEmailFields, type RebindDraft } from "./rebind-email";
import { AccountPicker, GmailPicker, RecentTasks } from "./task-pickers";
import { BatchPanel, SessionDetails } from "./task-progress";
import { RegistrationRecords } from "./registration-records";
import { RegistrationStats } from "./registration-stats";
import { MuseEmailPoolPanel } from "./email-pool";
import { BackupProxies, RegistrationProxy, RebindEgressNode } from "./task-route";
import { availableGmailQuery, privateMutation, stateLabel } from "./queries";
import { UpstreamButton } from "./upstream-response";
import { museFailure, type MuseDiagnostic, cancelMuseBatch, cancelMuseRegistration, getMuseBatch, getMuseRegistration, getMuseRegistrationOptions, useOmniMailDomains, resendMuseRegistrationOTP, startMuseBatch, startMuseRebind, startMuseRegistration, submitMuseRegistrationOTP, type InviteMode, type MuseBatchDTO, type MuseRegistrationSessionDTO } from "@/features/muse-register/muse-register-api";
import { selectedProxyQuery } from "@/features/settings/settings-api";

function unavailable(error: unknown) {
  return error instanceof ApiError && [401, 403, 404, 410].includes(error.status);
}

const emptyRebind: RebindDraft = { email: "", mailbox: "", country: "SG" };
const terminalStates = new Set(["done", "failed", "blocked", "cancelled"]);
const terminalBatchStates = new Set(["done", "failed", "cancelled"]);
const defaultInvites: { mode: InviteMode; text: string } = { mode: "global", text: "" };
const stateBadgeVariant: Record<string, "default" | "secondary" | "destructive" | "outline"> = {
  done: "default", failed: "destructive", blocked: "destructive", cancelled: "outline",
};

export function MuseRegisterPage() {
  const { t } = useTranslation();
  const adminId = useAuth().admin?.id;
  const [saved] = useState(() => parseRegistrationView(readPreference(adminId, "muse.registration")));
  const [searchParams, setSearchParams] = useSearchParams();
  const requestedMode = searchParams.get("mode");
  const optionsQuery = useQuery({ queryKey: ["muse-registration-options"], queryFn: getMuseRegistrationOptions });
  const mode = preferredOption(modes, requestedMode, saved.mode);
  const setMode = (next: typeof mode) => {
    const params = new URLSearchParams(searchParams);
    params.set("mode", next);
    params.delete("accountId");
    setSearchParams(params, { replace: true });
  };
  const [rebindAccountId, setRebindAccountId] = useState(() => searchParams.get("accountId") ?? saved.rebindAccountId);
  const [autoRebind, setAutoRebind] = useState(saved.autoRebind);
  const [rebindDraft, setRebindDraft] = useState<RebindDraft>({ ...emptyRebind, ...saved.rebindDraft });
  const [followUpDraft, setFollowUpDraft] = useState<RebindDraft>({ ...emptyRebind, ...saved.followUpDraft });
  const draft = mode === "rebind" ? rebindDraft : followUpDraft;
  const provider = draft.provider ?? optionsQuery.data?.defaultRebindEmailProvider ?? "manual";
  const createMailbox = (mode === "rebind" || (mode === "register" && autoRebind)) && provider === "omnimail" && !draft.email.trim();
  const domains = useOmniMailDomains(createMailbox);
  const domain = draft.domain ?? domains.data?.defaultDomain ?? "";
  const invalidDomain = createMailbox && (domains.isError || !domains.data?.domains.length || (domain !== "" && !domains.data.domains.includes(domain)));
  const rebind = { ...draft, provider, domain };
  const rebindInput = {
    deleteOld: rebind.deleteOld ?? false,
    emailProvider: rebind.provider, newEmail: rebind.email.trim() || undefined,
    omnimailDomain: createMailbox ? domain : undefined,
    mailbox: rebind.provider !== "manual" && !createMailbox ? rebind.mailbox.trim() || undefined : undefined,
    country: rebind.country.trim() || undefined,
  };
  const [poolId, setPoolId] = useState(saved.poolId);
  const registrationPool = useQuery({
    ...availableGmailQuery(1, "", poolId),
    enabled: mode === "register",
    refetchInterval: ({ state }) => !state.error && (poolId !== "auto" || state.data?.total === 0) ? 15_000 : false,
  });
  const availableCount = registrationPool.data?.total ?? 0;
  const selectedAddress = registrationPool.data?.items.find((item) => String(item.id) === poolId);
  const unavailableSelection = poolId !== "auto" && !selectedAddress;
  const cannotRegister = registrationPool.isError || !availableCount || unavailableSelection;
  const [inviteDrafts, setInviteDrafts] = useState({
    register: { mode: saved.registerInvite, text: "" }, batch: { mode: saved.batchInvite, text: "" },
  });
  const invites = mode === "register" || mode === "batch" ? inviteDrafts[mode] : defaultInvites;
  function setInvites(next: typeof defaultInvites) {
    setInviteDrafts((drafts) => ({ ...drafts, [mode]: next }));
  }
  const inviteCodes = invites.mode === "custom"
    ? invites.text.split(/[\n,;]+/).map((code) => code.trim()).filter(Boolean)
    : undefined;
  const [proxyProfileId, setProxyProfileId] = useState(saved.proxyProfileId);
  const [autoRotateProxy, setAutoRotateProxy] = useState(saved.autoRotateProxy);
  const [backupProxyIds, setBackupProxyIds] = useState(saved.backupProxyIds);
  const registrationMode = mode === "register" || mode === "batch";
  const primaryProfileQuery = useQuery(selectedProxyQuery(registrationMode ? proxyProfileId : ""));
  const primarySticky = primaryProfileQuery.data?.sticky === true;
  const needsBackup = autoRotateProxy && backupProxyIds.length === 0 && !primarySticky;
  const invalidRoute = registrationMode && !!proxyProfileId && (!primaryProfileQuery.isSuccess || needsBackup);
  const taskOptions = {
    inviteMode: invites.mode, inviteCodes, proxyProfileId: proxyProfileId || "0",
    autoRotateProxy, backupProxyIds: autoRotateProxy ? backupProxyIds : undefined,
  };
  const inviteCount = optionsQuery.data?.inviteCodeCount;
  const [firstName, setFirstName] = useState("");
  const [lastName, setLastName] = useState("");
  const [dateOfBirth, setDateOfBirth] = useState("");
  const [rebindNodeId, setRebindNodeId] = useState(saved.rebindNodeId);
  const [sessionId, setSessionId] = useState(saved.sessionId);
  const [batchLines, setBatchLines] = useState("");
  const [usePool, setUsePool] = useState(saved.usePool);
  const [batchId, setBatchId] = useState(saved.batchId);
  const [lastBatch, setLastBatch] = useState<MuseBatchDTO | null>(null);
  const [startError, setStartError] = useState<{ message: string; diagnostic?: MuseDiagnostic }>();
  const queryClient = useQueryClient();
  const cacheSession = (data: MuseRegistrationSessionDTO) => {
    const queryKey = ["muse-registration", data.sessionId];
    // An action finishing after navigation must not recreate the removed session.
    void queryClient.cancelQueries({ queryKey, exact: true });
    queryClient.setQueriesData({ queryKey, exact: true }, data);
  };

  useEffect(() => () => {
    if (sessionId) queryClient.removeQueries({ queryKey: ["muse-registration", sessionId], exact: true });
  }, [queryClient, sessionId]);

  const sessionQuery = useQuery({
    queryKey: ["muse-registration", sessionId],
    queryFn: ({ signal }) => getMuseRegistration(sessionId as string, signal),
    enabled: (query) => Boolean(sessionId) && !query.state.error && !terminalStates.has(query.state.data?.state ?? ""),
    retry: false,
    refetchInterval: (query) => {
      if (query.state.error) return false;
      const state = query.state.data?.state;
      return state && terminalStates.has(state) ? false : 1500;
    },
  });
  const expired = unavailable(sessionQuery.error);
  const session = sessionQuery.isError ? undefined : sessionQuery.data;
  const completedResult = session?.state === "done" && session.kind === "register" ? session.registrationResult : undefined;
  const batchQuery = useQuery({
    gcTime: 0,
    queryKey: ["muse-batch", batchId],
    queryFn: ({ signal }) => getMuseBatch(batchId as string, signal),
    enabled: Boolean(batchId),
    retry: (count, error) => count < 2 && !unavailable(error),
    refetchInterval: (query) => {
      if (query.state.error) return unavailable(query.state.error) ? false : 5000;
      const state = query.state.data?.state;
      return state && terminalBatchStates.has(state) ? false : 1500;
    },
  });
  const batch = unavailable(batchQuery.error) ? null : batchQuery.data ?? lastBatch;

  const view = serializeRegistrationView({
    mode, proxyProfileId, autoRotateProxy, backupProxyIds, poolId, rebindAccountId, rebindNodeId, rebindDraft, followUpDraft, autoRebind, usePool,
    registerInvite: inviteDrafts.register.mode, batchInvite: inviteDrafts.batch.mode,
    sessionId: expired ? null : sessionId,
    batchId: unavailable(batchQuery.error) ? null : batchId,
  });
  useEffect(() => { writePreference(adminId, "muse.registration", view); }, [adminId, view]);
  useEffect(() => {
    if (!session?.state || !terminalStates.has(session.state)) return;
    void queryClient.invalidateQueries({ queryKey: ["muse-email-pool"] });
    if (!session.accountId) return;
    void queryClient.invalidateQueries({ queryKey: ["accounts"] });
  }, [queryClient, session?.sessionId, session?.accountId, session?.state]);
  useEffect(() => {
    if (batch?.state && terminalBatchStates.has(batch.state)) {
      void queryClient.invalidateQueries({ queryKey: ["muse-email-pool"] });
      void queryClient.invalidateQueries({ queryKey: ["accounts"] });
    }
  }, [batch?.state, queryClient]);

  // Per-call success handlers run only while the page is still mounted.
  function showSession(data: MuseRegistrationSessionDTO) {
    queryClient.setQueryData(["muse-registration", data.sessionId], data);
    setSessionId(data.sessionId);
  }
  const refreshPool = () => { void queryClient.invalidateQueries({ queryKey: ["muse-email-pool"] }); };
  const startOptions = {
    ...privateMutation,
    onMutate: () => {
      setSessionId(null);
      setStartError(undefined);
    },
    onError: (error: Error) => {
      setStartError({ diagnostic: museFailure(error), message: error instanceof ApiError && ["museNewSessionStorage", "museRegistrationInvalid", "museRegistrationStartFailed", "museProxyFailed", "adminUnauthorized", "invalidRequest"].includes(error.code)
        ? error.message : t("apiErrors.museRegistrationFailed") });
    },
  };
  const startMutation = useMutation({ ...startOptions, mutationFn: startMuseRegistration, onSettled: refreshPool });
  const rebindMutation = useMutation({ ...startOptions, mutationFn: startMuseRebind });
  const otpMutation = useMutation({
    ...privateMutation,
    mutationFn: (code: string) => submitMuseRegistrationOTP(sessionId as string, code),
    onSuccess: (data) => {
      cacheSession(data);
      if (data.state === "done" && data.registrationResult && data.registrationResult !== "success") {
        toast.info(t(`museRegister.records.status.${data.registrationResult}`));
      } else if (data.state === "done") toast.success(t(data.kind === "rebind" ? "museRegister.rebindDone" : "museRegister.done"));
      else if (data.state === "failed" || data.state === "blocked") toast.error(data.errorMessage || t("museRegister.failed"));
    },
    onError: (error: Error) => toast.error(error.message),
  });
  const resendMutation = useMutation({
    ...privateMutation,
    mutationFn: () => resendMuseRegistrationOTP(sessionId as string),
    onSuccess: (data) => {
      cacheSession(data);
      if (data.errorMessage) toast.error(data.errorMessage);
      else if (data.state === "awaiting_otp") toast.success(t("museRegister.resent"));
    },
    onError: (error: Error) => toast.error(error.message),
  });
  const cancelMutation = useMutation({
    ...privateMutation,
    mutationFn: () => cancelMuseRegistration(sessionId as string),
    onSuccess: (data) => { cacheSession(data); if (data.state === "cancelled") toast.success(t("museRegister.cancelled")); },
    onError: (error: Error) => toast.error(error.message),
  });
  const batchStartMutation = useMutation({
    ...privateMutation,
    onMutate: () => { setBatchId(null); setLastBatch(null); setStartError(undefined); },
    mutationFn: startMuseBatch,
    onSettled: refreshPool,
    onSuccess: (data, input) => {
      if (!input.usePool) setBatchLines("");
      setInviteDrafts((drafts) => ({ ...drafts, batch: defaultInvites }));
      queryClient.setQueryData(["muse-batch", data.id], data);
      setBatchId(data.id);
      setLastBatch(data);
      toast.success(t("museRegister.batchStarted"));
    },
    onError: (error: Error) => {
      setStartError({ diagnostic: museFailure(error), message: error instanceof ApiError && ["museRegistrationInvalid", "adminUnauthorized", "invalidRequest"].includes(error.code)
        ? error.message : t("apiErrors.museRegistrationFailed") });
    },
  });
  const batchCancelMutation = useMutation({
    ...privateMutation,
    mutationFn: () => cancelMuseBatch(batchId as string),
    onSuccess: (data) => { queryClient.setQueryData(["muse-batch", data.id], data); setLastBatch(data); if (data.state === "cancelled") toast.success(t("museRegister.batchCancelled")); },
    onError: (error: Error) => toast.error(error.message),
  });

  const active = Boolean(sessionId) && !expired && !terminalStates.has(session?.state ?? "");
  const batchActive = Boolean(batchId) && !unavailable(batchQuery.error) && !terminalBatchStates.has(batch?.state ?? "");
  const submitting = otpMutation.isPending || resendMutation.isPending || cancelMutation.isPending;
  const starting = startMutation.isPending || rebindMutation.isPending || batchStartMutation.isPending;
  const acting = starting || submitting || batchCancelMutation.isPending;
  const busy = acting || (mode === "batch" ? batchActive : active);
  // A pending mutation is still tied to its HTTP request. Once the task exists,
  // only the status query is tied to this page and it is safe to leave.
  useEffect(() => {
    if (!acting) return;
    const warn = (event: BeforeUnloadEvent) => {
      event.preventDefault();
      event.returnValue = true;
    };
    window.addEventListener("beforeunload", warn);
    return () => window.removeEventListener("beforeunload", warn);
  }, [acting]);
  // The backend owns the follow-up and its proxy snapshot. Only follow a
  // checkpointed child session; UI refreshes must never submit another rebind.
  if (session?.nextSessionId && session.sessionId === sessionId && session.nextSessionId !== sessionId) {
    setSessionId(session.nextSessionId);
  }

  const handleStart = () => {
    if (cannotRegister || invalidRoute) return;
    if (autoRebind && rebind.provider === "manual" && !rebindInput.newEmail) {
      toast.error(t("museRegister.newEmailRequired"));
      return;
    }
    startMutation.mutate({
      emailProvider: "gmail", emailPoolId: poolId === "auto" ? undefined : Number(poolId),
      ...taskOptions, autoRebind: autoRebind ? rebindInput : undefined,
      firstName: firstName.trim() || undefined, lastName: lastName.trim() || undefined,
      dateOfBirth: dateOfBirth.trim() || undefined,
    }, {
      onSuccess: (data) => {
        setInviteDrafts((drafts) => ({ ...drafts, register: defaultInvites }));
        setFirstName("");
        setLastName("");
        setDateOfBirth("");
        setPoolId("auto");
        showSession(data);
      },
      onSettled: startMutation.reset,
    });
  };

  const handleStartRebind = () => {
    if (!rebindAccountId) { toast.error(t("museRegister.accountRequired")); return; }
    if (rebind.provider === "manual" && !rebindInput.newEmail) { toast.error(t("museRegister.newEmailRequired")); return; }
    if (!Number.isSafeInteger(Number(rebindAccountId)) || (rebindNodeId && !Number.isSafeInteger(Number(rebindNodeId)))) {
      toast.error(t("museRegister.invalidId"));
      return;
    }
    rebindMutation.mutate({
      ...rebindInput, accountId: Number(rebindAccountId), egressNodeId: rebindNodeId ? Number(rebindNodeId) : undefined,
    }, { onSuccess: showSession, onSettled: rebindMutation.reset });
  };

  const handleStartBatch = () => {
    if (invalidRoute) return;
    if (usePool) {
      batchStartMutation.mutate({ lines: [], usePool: true, ...taskOptions }, { onSettled: batchStartMutation.reset });
      return;
    }
    const lines = batchLines.split(/\r?\n/).map((item) => item.trim()).filter(Boolean);
    if (!lines.length) { toast.error(t("museRegister.batchEmpty")); return; }
    const max = optionsQuery.data?.batchMaxEmails ?? 20;
    if (lines.length > max) { toast.error(t("museRegister.batchLimitExceeded", { max })); return; }
    batchStartMutation.mutate({ lines, ...taskOptions }, { onSettled: batchStartMutation.reset });
  };

  const backupOptions = proxyProfileId && primaryProfileQuery.isSuccess && (
    <BackupProxies primary={proxyProfileId} sticky={primarySticky} enabled={autoRotateProxy} onEnabledChange={setAutoRotateProxy}
      ids={backupProxyIds} onChange={setBackupProxyIds} />
  );
  const statusError = sessionQuery.error instanceof ApiError && sessionQuery.error.status === 403
    ? t("apiErrors.museRegistrationForbidden")
    : sessionQuery.error instanceof ApiError && sessionQuery.error.status === 401
      ? t("apiErrors.adminUnauthorized")
      : expired ? t("museRegister.expired") : t("museRegister.readFailed");
  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <Tabs className="min-w-0 max-w-full overflow-x-auto max-sm:w-full" value={mode} onValueChange={(value) => { setStartError(undefined); setMode(value as typeof mode); }}>
          <TabsList className="grid h-auto w-full min-w-max grid-cols-3 gap-0.5 p-1 max-sm:rounded-xl sm:w-fit sm:grid-cols-6 sm:gap-1">
            <TabsTrigger value="register" className="h-8 px-1 text-xs sm:px-4" disabled={acting}>{t("museRegister.modeRegister")}</TabsTrigger>
            <TabsTrigger value="rebind" className="h-8 px-1 text-xs sm:px-4" disabled={acting}>{t("museRegister.modeRebind")}</TabsTrigger>
            <TabsTrigger value="batch" className="h-8 px-1 text-xs sm:px-4" disabled={acting}>{t("museRegister.modeBatch")}</TabsTrigger>
            <TabsTrigger value="pool" className="h-8 px-1 text-xs sm:px-4" disabled={acting}>{t("museRegister.modePool")}</TabsTrigger>
            <TabsTrigger value="records" className="h-8 px-1 text-xs sm:px-4" disabled={acting}>{t("museRegister.records.tab")}</TabsTrigger>
            <TabsTrigger value="stats" className="h-8 px-1 text-xs sm:px-4" disabled={acting}>{t("museRegister.stats.tab")}</TabsTrigger>
          </TabsList>
        </Tabs>
      <RecentTasks disabled={acting} onSelect={(task) => {
        setStartError(undefined);
        setMode(task.type);
        if (task.type === "batch") {
          setLastBatch(null);
          setBatchId(task.id);
          void queryClient.invalidateQueries({ queryKey: ["muse-batch", task.id] });
        } else {
          setSessionId(task.id);
          void queryClient.invalidateQueries({ queryKey: ["muse-registration", task.id] });
        }
      }} />
      </div>
      <div className={`grid gap-4 xl:grid-cols-[minmax(0,1fr)_minmax(0,1.05fr)] ${mode === "pool" || mode === "stats" || mode === "records" ? "hidden" : ""}`}>
        <section className="min-w-0 rounded-xl border border-border/70 bg-card p-4">
          <div className="mb-3 flex flex-wrap items-center gap-2">
            <UserPlus className="h-4 w-4 text-primary" />
            <h2 className="text-sm font-medium">{mode === "rebind" ? t("museRegister.rebindTitle") : mode === "batch" ? t("museRegister.batchTitle") : t("museRegister.formTitle")}</h2>
          </div>
          <fieldset disabled={busy} className="grid min-w-0 gap-3 sm:grid-cols-2">
            {mode === "rebind" ? (
              <>
                <div className="space-y-1.5 sm:col-span-2">
                  <Label htmlFor="muse-rebind-account">{t("museRegister.rebindAccount")}</Label>
                  <AccountPicker value={rebindAccountId} onChange={(id) => {
                    setRebindAccountId(id);
                    if (searchParams.has("accountId")) setMode("rebind");
                  }} />
                </div>
                <RebindEmailFields draft={rebind} domains={domains} onChange={setRebindDraft} />
                <RebindEgressNode value={rebindNodeId} onChange={setRebindNodeId} />
              </>
            ) : null}
            {mode === "register" && (
              <div className="min-w-0 space-y-1.5">
                <div className="flex items-center justify-between gap-2">
                  <Label htmlFor="muse-reg-gmail">{t("museRegister.gmailAddress")}</Label>
                  <Button type="button" variant="link" className="h-auto px-0 text-xs" onClick={() => setMode("pool")}>{t("museRegister.managePool")}</Button>
                </div>
                <GmailPicker value={poolId} onChange={setPoolId} disabled={busy || registrationPool.isPending || registrationPool.isError}
                  label={active && session?.kind === "register" && session.email ? session.email : registrationPool.isPending ? t("common.loading")
                    : registrationPool.isError ? t("museRegister.poolFailed") : unavailableSelection ? t("museRegister.poolUnavailable")
                    : selectedAddress?.email ?? (availableCount ? t("museRegister.poolAuto", { count: availableCount }) : t("museRegister.noGmail"))} />
              </div>
            )}
            {mode === "batch" ? (
              <>
                <div className="sm:col-span-2 rounded-lg border border-border/70 bg-secondary/15 p-3">
                  <div className="flex items-center gap-3">
                    <Switch id="muse-batch-use-pool" checked={usePool} onCheckedChange={setUsePool} />
                    <div className="min-w-0">
                      <Label htmlFor="muse-batch-use-pool">{t("museRegister.usePool")}</Label>
                      <p className="mt-0.5 text-xs text-muted-foreground">{t("museRegister.usePoolHelp")}</p>
                    </div>
                  </div>
                </div>
                {!usePool ? (
                <div className="space-y-1.5 sm:col-span-2">
                  <Label htmlFor="muse-batch-lines">{t("museRegister.batchLines")}</Label>
                  <Textarea id="muse-batch-lines" rows={9} value={batchLines} onChange={(event) => setBatchLines(event.target.value)} className="font-mono text-xs" placeholder={"user1@gmail.com----client_id----client_secret----refresh_token\nuser2@gmail.com----client_id----client_secret----refresh_token"} />
                  <p className="text-xs text-muted-foreground">{t("museRegister.batchLinesHelp", { max: optionsQuery.data?.batchMaxEmails ?? 20 })}</p>
                </div>
                ) : null}
              </>
            ) : null}
            {(mode === "register" || mode === "batch") && (
              <RegistrationProxy value={proxyProfileId} onChange={(id) => {
                if (id === proxyProfileId) return;
                setProxyProfileId(id);
                setBackupProxyIds([]);
                setAutoRotateProxy(false);
              }} />
            )}
            {mode === "register" && !busy && (
              <div className="-mt-1 flex items-center gap-2 text-xs text-muted-foreground sm:col-span-2">
                {registrationPool.isError ? <><span role="alert">{t("museRegister.poolFailed")}</span>
                  <Button type="button" variant="link" className="h-auto p-0" onClick={() => void registrationPool.refetch()}>{t("common.retry")}</Button></>
                  : registrationPool.isPending ? <Spinner />
                  : unavailableSelection ? t("museRegister.poolUnavailable")
                  : !availableCount ? t("museRegister.addGmailHelp") : t("museRegister.poolHint")}
              </div>
            )}
            {mode === "register" ? (
              <>
                {backupOptions}
                <div className="sm:col-span-2 rounded-lg border border-border/70 bg-secondary/15 p-3">
                  <div className="flex items-center gap-3">
                    <Switch id="muse-auto-rebind" checked={autoRebind} onCheckedChange={setAutoRebind} />
                    <div className="min-w-0">
                      <Label htmlFor="muse-auto-rebind">{t("museRegister.autoRebind")}</Label>
                      <p className="mt-0.5 text-xs text-muted-foreground">{t("museRegister.autoRebindHelp")}</p>
                    </div>
                  </div>
                  {autoRebind ? (
                    <div className="mt-3 grid gap-3 sm:grid-cols-2">
                      <RebindEmailFields draft={rebind} domains={domains} onChange={setFollowUpDraft} />
                    </div>
                  ) : null}
                </div>
                <div className="space-y-1.5">
                  <Label htmlFor="muse-reg-first-name">{t("museRegister.firstName")}</Label>
                  <Input id="muse-reg-first-name" value={firstName} onChange={(event) => setFirstName(event.target.value)} placeholder={t("museRegister.randomPlaceholder")} />
                </div>
                <div className="space-y-1.5">
                  <Label htmlFor="muse-reg-last-name">{t("museRegister.lastName")}</Label>
                  <Input id="muse-reg-last-name" value={lastName} onChange={(event) => setLastName(event.target.value)} placeholder={t("museRegister.randomPlaceholder")} />
                </div>
                <div className="space-y-1.5">
                  <Label htmlFor="muse-reg-dob">{t("museRegister.dateOfBirth")}</Label>
                  <Input id="muse-reg-dob" value={dateOfBirth} onChange={(event) => setDateOfBirth(event.target.value)} placeholder="YYYY-MM-DD" />
                </div>
              </>
            ) : null}
            {(mode === "register" || mode === "batch") && (
              <div className="space-y-1.5">
                <Label htmlFor="muse-invite-mode">{t("museRegister.inviteCodes")}</Label>
                <Select value={invites.mode} onValueChange={(value: InviteMode) => setInvites({ mode: value, text: "" })}>
                  <SelectTrigger id="muse-invite-mode"><SelectValue /></SelectTrigger>
                  <SelectContent>
                    <SelectItem value="global">
                      {t("museRegister.inviteGlobal")}{inviteCount !== undefined && ` (${inviteCount})`}
                    </SelectItem>
                    <SelectItem value="custom">{t("museRegister.inviteCustom")}</SelectItem>
                    <SelectItem value="none">{t("museRegister.inviteNone")}</SelectItem>
                  </SelectContent>
                </Select>
              </div>
            )}
            {invites.mode === "custom" && (
              <Textarea rows={2} className="min-h-16 sm:col-span-2" aria-label={t("museRegister.inviteCustom")} required
                autoComplete="off" placeholder={t("museRegister.invitePlaceholder")} value={invites.text}
                onChange={(event) => setInvites({ mode: "custom", text: event.target.value })} />
            )}
            {mode === "batch" && backupOptions}
          </fieldset>
          <div className="mt-4 flex flex-wrap items-center gap-2">
            <Button onClick={mode === "batch" ? handleStartBatch : mode === "rebind" ? handleStartRebind : handleStart} disabled={busy || invalidDomain || invalidRoute || inviteCodes?.length === 0 || (mode === "register" && cannotRegister)}>
              {starting ? <Spinner /> : <Send />}
              {mode === "batch" ? t("museRegister.startBatch") : mode === "rebind" ? t("museRegister.startRebind") : t("museRegister.start")}
            </Button>
            {starting && <span role="status" className="text-xs text-muted-foreground">{t("museRegister.creatingTask")}</span>}
            {mode !== "batch" && active && session ? (
              <Button variant="outline" onClick={() => cancelMutation.mutate(undefined, { onSettled: cancelMutation.reset })} disabled={submitting || ["confirming", "rebind_starting", "resending"].includes(session.state)}>
                <XCircle />{t("museRegister.cancel")}
              </Button>
            ) : null}
          </div>
        </section>

        <section className={`min-w-0 rounded-xl border border-border/70 bg-card p-4 ${mode === "batch" ? "hidden" : ""}`}>
          <div className="mb-3 flex flex-wrap items-center gap-2">
            <RefreshCw className="h-4 w-4 text-primary" />
            <h2 className="text-sm font-medium">{t(session?.kind === "rebind" || mode === "rebind" ? "museRegister.rebindSession" : "museRegister.sessionTitle")}</h2>
            {completedResult && completedResult !== "success" ? (
              <Badge variant="outline" className="gap-1 text-amber-700 dark:text-amber-400">
                <AlertCircle className="size-3" />{t(`museRegister.records.status.${completedResult}`)}
              </Badge>
            ) : session ? <Badge variant={stateBadgeVariant[session.state] ?? "secondary"}>{stateLabel(session.state, t)}</Badge> : null}
            {sessionQuery.isFetching && sessionId ? <Spinner className="ml-auto" /> : null}
          </div>
          {startError || sessionQuery.isError ? (
            <div role="alert" className="flex items-start gap-2 rounded-lg border border-destructive/30 bg-destructive/5 p-3 text-sm text-destructive">
              <AlertCircle className="mt-0.5 size-4 shrink-0" />
              <div className="min-w-0 space-y-2">
                <p className="break-words leading-5">{startError?.message || statusError}</p>
                <ConnectionPhases phases={startError?.diagnostic?.phases} failed />
                <UpstreamButton diagnostic={startError?.diagnostic} />
                {sessionQuery.isError && !expired ? (
                  <Button variant="outline" size="sm" disabled={sessionQuery.isFetching} onClick={() => void sessionQuery.refetch()}>
                    <RefreshCw />{t("museRegister.refreshStatus")}
                  </Button>
                ) : null}
              </div>
            </div>
          ) : !session ? (
            <p role="status" className="py-10 text-center text-sm text-muted-foreground">{starting ? t("museRegister.states.starting") : t("museRegister.empty")}</p>
          ) : (
            <SessionDetails session={session} submitting={submitting} pending={otpMutation.isPending}
              onSubmit={(code) => otpMutation.mutate(code, { onSettled: otpMutation.reset })}
              onResend={() => resendMutation.mutate(undefined, { onSettled: resendMutation.reset })} />
          )}
        </section>
      </div>
      {mode === "batch" ? (
        <BatchPanel
          batch={batch}
          error={startError?.message || (batchQuery.isError ? batchQuery.error.message : "")}
          fetching={batchQuery.isFetching}
          cancelling={batchCancelMutation.isPending}
          onCancel={() => batchCancelMutation.mutate()}
          onRefresh={batchId && !unavailable(batchQuery.error) ? () => void batchQuery.refetch() : undefined}
        />
      ) : null}
      {mode === "pool" ? <MuseEmailPoolPanel /> : null}
      {mode === "records" && <RegistrationRecords />}
      {mode === "stats" && <RegistrationStats />}
    </div>
  );
}
