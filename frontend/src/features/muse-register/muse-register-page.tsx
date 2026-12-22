import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { AlertCircle, LogIn, RefreshCw, Send, UserPlus, XCircle } from "lucide-react";
import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { useSearchParams } from "react-router-dom";
import { toast } from "sonner";
import { ConnectionPhases } from "@/shared/components/connection-phases";
import { useAuth } from "@/shared/auth/use-auth";
import { preferredOption, readPreference, writePreference } from "@/shared/lib/admin-preferences";
import { canAct } from "./task-actions";
import { restoreTaskIds, modes, parseRegistrationView, serializeRegistrationView } from "./registration-view";
import { ApiError } from "@/shared/api/client";
import { Badge } from "@/components/ui/badge";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Spinner } from "@/components/ui/spinner";
import { Switch } from "@/components/ui/switch";
import { Textarea } from "@/components/ui/textarea";
import { Tabs, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { RebindEmailFields, type RebindDraft } from "./rebind-email";
import { AccountPicker, DomainLoginPicker, GmailPicker, RecentTasks } from "./task-pickers";
import { CheckBindingButton } from "./binding-dialog";
import { BatchPanel, SessionDetails } from "./task-progress";
import { RegistrationRecords } from "./registration-records";
import { RegistrationStats } from "./registration-stats";
import { MuseEmailPoolPanel } from "./email-pool";
import { BackupProxies, RegistrationProxy, RebindEgressNode } from "./task-route";
import { availableGmailQuery, gmailPoolQuery, privateMutation, stateLabel } from "./queries";
import { UpstreamButton } from "./upstream-response";
import {
  cancelMuseBatch, cancelMuseLogin, cancelMuseRegistration, continueMuseRegistrationLogin,
  getMuseBatch, getMuseLogin, getMuseRegistration, getMuseRegistrationOptions, museFailure,
  resendMuseLoginOTP, resendMuseRegistrationOTP, startMuseBatch, startMuseLogin, startMuseRebind,
  startMuseRegistration, selectMuseAccount, submitMuseLoginOTP, submitMuseRegistrationOTP, useOmniMailDomains,
  type InviteMode, type MuseBatchDTO, type MuseDiagnostic, type MuseRegistrationSessionDTO,
} from "@/features/muse-register/muse-register-api";
import { listAccounts } from "@/features/accounts/accounts-api";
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

function useTaskSession(sessionId: string | null, domainLogin: boolean) {
  const queryClient = useQueryClient();
  useEffect(() => () => {
    if (sessionId) queryClient.removeQueries({ queryKey: ["muse-registration", sessionId], exact: true });
  }, [queryClient, sessionId]);

  const sessionQuery = useQuery({
    queryKey: ["muse-registration", sessionId],
    queryFn: ({ signal }) => (domainLogin ? getMuseLogin : getMuseRegistration)(sessionId as string, signal),
    enabled: (query) => Boolean(sessionId) && !query.state.error && !terminalStates.has(query.state.data?.state ?? ""),
    retry: false,
    refetchInterval: (query) => {
      if (query.state.error) return false;
      const state = query.state.data?.state;
      if (state === "starting" || state === "sending_otp") return 750;
      return state && terminalStates.has(state) ? false : 1500;
    },
  });
  const currentSession = sessionQuery.data;
  useEffect(() => {
    if (!currentSession?.state || !terminalStates.has(currentSession.state)) return;
    void queryClient.invalidateQueries({ queryKey: ["muse-email-pool"] });
    void queryClient.invalidateQueries({ queryKey: ["muse-registration-records"] });
    void queryClient.invalidateQueries({ queryKey: ["muse-registration-stats"] });
    if (!currentSession.accountId) return;
    void queryClient.invalidateQueries({ queryKey: ["accounts"] });
  }, [queryClient, currentSession?.sessionId, currentSession?.accountId, currentSession?.state]);
  return sessionQuery;
}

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
  const validRebindId = /^[1-9]\d*$/.test(rebindAccountId) && Number.isSafeInteger(Number(rebindAccountId));
  const rebindLookup = useQuery({
    queryKey: ["accounts", "muse", "rebind-id", rebindAccountId],
    queryFn: () => listAccounts({ provider: "muse", search: `#${rebindAccountId}`, page: 1, pageSize: 1 }),
    enabled: mode === "rebind" && validRebindId,
    gcTime: 0, staleTime: 0, retry: false,
  });
  const selectedAccount = rebindLookup.data?.items.find((item) => item.id === rebindAccountId && item.provider === "muse");
  const accountMissing = !!rebindAccountId && (!validRebindId || (rebindLookup.isSuccess && !selectedAccount));
  const accountReady = !!selectedAccount && rebindLookup.isSuccess && !rebindLookup.isFetching;
  const [autoRebind, setAutoRebind] = useState(saved.autoRebind);
  const [rebindDraft, setRebindDraft] = useState<RebindDraft>({ ...emptyRebind, ...saved.rebindDraft });
  const [followUpDraft, setFollowUpDraft] = useState<RebindDraft>({ ...emptyRebind, ...saved.followUpDraft });
  const [manual, setManual] = useState(false);
  const [loginEmail, setLoginEmail] = useState("");
  const [loginChannel, setLoginChannel] = useState<"auto" | "manual">("auto");
  const domainLogin = mode === "login";
  const validLoginEmail = /^[a-z0-9._%+-]+@[a-z0-9.-]+\.[a-z]{2,}$/i.test(loginEmail.trim()) &&
    !/@(gmail|googlemail|icloud)\.com$/i.test(loginEmail.trim()) && !loginEmail.includes("..");
  const [gmail, setGmail] = useState("");
  const [afterLogin, setAfterLogin] = useState<{ id: number; email: string }>();
  const [poolId, setPoolId] = useState(saved.poolId);
  // Retain the operation with the selection. A released review address must
  // never turn into a registration just because a query was refreshed.
  const reviewId = !manual && poolId.startsWith("review:") ? poolId.slice(7) : "";
  const registrationPool = useQuery({
    ...availableGmailQuery(1, "", reviewId ? "auto" : poolId),
    enabled: mode === "register" && !manual && !reviewId,
    refetchInterval: ({ state }) => !state.error && (poolId !== "auto" || state.data?.total === 0) ? 15_000 : false,
  });
  const availableCount = registrationPool.data?.total ?? 0;
  const reviewPool = useQuery({
    ...gmailPoolQuery(1, 20, "", "login", reviewId),
    enabled: mode === "register" && !manual && (!!reviewId || !availableCount),
    refetchInterval: 15_000,
  });
  const reviewCount = reviewPool.data?.total ?? 0;
  const reviewMode = mode === "register" && !manual && (!!reviewId || (poolId === "auto" && registrationPool.isSuccess && !availableCount && reviewCount > 0));
  const selectedReview = reviewPool.data?.items.find((item) => item.canLogin && String(item.id) === reviewId);
  const selectedAddress = reviewId ? selectedReview : registrationPool.data?.items.find((item) => String(item.id) === poolId);
  const selectionQuery = reviewId || (registrationPool.isSuccess && !availableCount) ? reviewPool : registrationPool;
  const unavailableSelection = poolId !== "auto" && !selectedAddress;
  const cannotRegister = manual ? !/^[a-z0-9._%+-]+@(?:gmail|googlemail)\.com$/i.test(gmail.trim()) : !selectionQuery.isSuccess || unavailableSelection || (reviewMode ? !selectedReview : !availableCount);
  const draft = mode === "rebind" || afterLogin ? rebindDraft : followUpDraft;
  const provider = draft.provider ?? optionsQuery.data?.defaultRebindEmailProvider ?? "manual";
  const createMailbox = (mode === "rebind" || afterLogin !== undefined || (mode === "register" && !manual && !reviewMode && autoRebind)) && provider === "omnimail" && !draft.email.trim();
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
  const [inviteDrafts, setInviteDrafts] = useState({
    register: { mode: saved.registerInvite, text: "" }, batch: { mode: saved.batchInvite, text: "" },
  });
  const invites = (mode === "register" && !reviewMode) || mode === "batch" ? inviteDrafts[mode] : defaultInvites;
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
  const primaryProfileQuery = useQuery(selectedProxyQuery(registrationMode || domainLogin || mode === "pool" ? proxyProfileId : ""));
  const primarySticky = primaryProfileQuery.data?.sticky === true;
  const needsBackup = autoRotateProxy && backupProxyIds.length === 0 && !primarySticky;
  const invalidRoute = (registrationMode || domainLogin) && !!proxyProfileId && (!primaryProfileQuery.isSuccess || (registrationMode && !reviewMode && needsBackup));
  const taskOptions = {
    inviteMode: invites.mode, inviteCodes, proxyProfileId: proxyProfileId || "0",
    autoRotateProxy, backupProxyIds: autoRotateProxy ? backupProxyIds : undefined,
  };
  const inviteCount = optionsQuery.data?.inviteCodeCount;
  const [firstName, setFirstName] = useState("");
  const [lastName, setLastName] = useState("");
  const [dateOfBirth, setDateOfBirth] = useState("");
  const [rebindNodeId, setRebindNodeId] = useState(saved.rebindNodeId);
  const [taskIds, setTaskIds] = useState(() => {
    const ids = restoreTaskIds(saved);
    if (searchParams.has("accountId") && searchParams.get("accountId") !== saved.rebindAccountId) ids.rebind = null;
    return ids;
  });
  const slot = mode === "login" || mode === "rebind" ? mode : "register";
  const sessionId = taskIds[slot];
  function setSessionId(id: string | null, target: keyof typeof taskIds = slot) {
    setTaskIds((ids) => ({ ...ids, [target]: id }));
  }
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

  const registration = useTaskSession(taskIds.register, false);
  const login = useTaskSession(taskIds.login, true);
  const binding = useTaskSession(taskIds.rebind, false);
  const sessionQuery = { register: registration, login, rebind: binding }[slot];
  const expired = unavailable(sessionQuery.error);
  const currentSession = sessionQuery.isError ? undefined : sessionQuery.data;
  const actual = currentSession?.kind;
  const session = mode === slot && (!actual || actual === slot) ? currentSession : undefined;
  // Correct a legacy shared reference without displaying its controls here.
  if (actual && actual !== slot && (actual === "register" || actual === "login" || actual === "rebind")) {
    setTaskIds({ ...taskIds, [slot]: null, [actual]: taskIds[actual] ?? sessionId });
  }
  // A login check can establish that this address needs registration.
  // Never convert that response into a submission or select a different Gmail.
  const unregistered = session?.kind === "register" && session.state === "failed" &&
    !session.accountId && session.errorCode === "account_not_found" && session.upstream?.status === 200;
  const checkedEmail = unregistered ? session.email ?? "" : "";
  const releasedAddress = useQuery({
    ...availableGmailQuery(1, checkedEmail),
    enabled: !!checkedEmail && session?.emailProvider === "gmail",
  });
  const released = releasedAddress.data?.items.find((item) => item.email.toLowerCase() === checkedEmail.toLowerCase());
  const prepareRegistration = checkedEmail && (session?.emailProvider === "manual" || released) ? () => {
    setMode("register");
    setManual(!released);
    setGmail(released ? "" : checkedEmail);
    setPoolId(released ? String(released.id) : "auto");
    setSessionId(null);
    setStartError(undefined);
    setAutoRebind(false);
  } : undefined;
  const completedResult = session?.state === "done" && (session.kind === "register" || session.kind === "login") ? session.registrationResult : undefined;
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
    mode, proxyProfileId, autoRotateProxy, backupProxyIds, poolId, rebindAccountId: accountMissing ? "" : rebindAccountId, rebindNodeId, rebindDraft, followUpDraft, autoRebind, usePool,
    registerInvite: inviteDrafts.register.mode, batchInvite: inviteDrafts.batch.mode,
    sessionId: unavailable(registration.error) ? null : taskIds.register,
    loginSessionId: unavailable(login.error) ? null : taskIds.login,
    rebindSessionId: unavailable(binding.error) ? null : taskIds.rebind,
    batchId: unavailable(batchQuery.error) ? null : batchId,
  });
  useEffect(() => { writePreference(adminId, "muse.registration", view); }, [adminId, view]);
  useEffect(() => {
    if (batch?.state && (batch.completed || terminalBatchStates.has(batch.state))) {
      void queryClient.invalidateQueries({ queryKey: ["muse-registration-records"] });
      void queryClient.invalidateQueries({ queryKey: ["muse-registration-stats"] });
      void queryClient.invalidateQueries({ queryKey: ["muse-email-pool"] });
      void queryClient.invalidateQueries({ queryKey: ["accounts"] });
    }
  }, [batch?.state, batch?.completed, queryClient]);

  // Per-call success handlers run only while the page is still mounted.
  function showSession(data: MuseRegistrationSessionDTO) {
    queryClient.setQueryData(["muse-registration", data.sessionId], data);
    setSessionId(data.sessionId, data.kind === "login" || data.kind === "rebind" ? data.kind : "register");
  }
  const refreshPool = () => { void queryClient.invalidateQueries({ queryKey: ["muse-email-pool"] }); };
  const startOptions = {
    ...privateMutation,
    onMutate: () => {
      setSessionId(null);
      setStartError(undefined);
    },
    onError: (error: Error) => {
      if (museFailure(error)?.errorCode === "rebind_account_missing") {
        void queryClient.invalidateQueries({ queryKey: ["accounts", "muse"] });
      }
      setStartError({ diagnostic: museFailure(error), message: error instanceof ApiError && ["museNewSessionStorage", "museRegistrationInvalid", "museRegistrationStartFailed", "museProxyFailed", "adminUnauthorized", "invalidRequest"].includes(error.code)
        ? error.message : t("apiErrors.museRegistrationFailed") });
    },
  };
  const startMutation = useMutation({ ...startOptions, mutationFn: startMuseRegistration, onSettled: refreshPool });
  const domainLoginMutation = useMutation({ ...startOptions, mutationFn: startMuseLogin, onSettled: refreshPool });
  const rebindMutation = useMutation({ ...startOptions, mutationFn: startMuseRebind });
  const nextRebind = useMutation({
    ...privateMutation, mutationFn: startMuseRebind, onSettled: refreshPool,
    onSuccess: (data, input) => {
      setRebindAccountId(String(input.accountId));
      setMode("rebind");
      setStartError(undefined);
      setAfterLogin(undefined);
      showSession(data);
    },
  });
  const loginMutation = useMutation({
    ...privateMutation,
    mutationFn: continueMuseRegistrationLogin,
    onSuccess: cacheSession,
    onError: (error: Error) => toast.error(error.message),
  });
  const otpMutation = useMutation({
    ...privateMutation,
    mutationFn: (input: string | { metaAccountId: string }) => typeof input === "string"
      ? (session?.kind === "login" ? submitMuseLoginOTP : submitMuseRegistrationOTP)(sessionId as string, input)
      : selectMuseAccount(sessionId as string, session?.kind === "login", input.metaAccountId),
    onSuccess: (data) => {
      cacheSession(data);
      if (data.bindingReview) toast.warning(t("museRegister.bindingReviewHelp"));
      else if (data.state === "done" && data.registrationResult && data.registrationResult !== "success") {
        toast.info(t(`museRegister.records.status.${data.registrationResult}`));
      } else if (data.state === "done") toast.success(t(data.kind === "rebind" ? "museRegister.rebindDone" : data.result?.existing ? "museRegister.loginSaved" : "museRegister.done"));
      else if (data.state === "failed" || data.state === "blocked") toast.error(data.kind === "login" && data.errorCode === "account_not_found" ? t("museRegister.domainNotFound") : data.errorMessage || t("museRegister.failed"));
    },
    onError: (error: Error) => toast.error(error.message),
  });
  const resendMutation = useMutation({
    ...privateMutation,
    mutationFn: () => (session?.kind === "login" ? resendMuseLoginOTP : resendMuseRegistrationOTP)(sessionId as string),
    onSuccess: (data) => {
      cacheSession(data);
      if (data.errorMessage) toast.error(data.errorMessage);
      else if (data.startup?.dispatchPending) toast.info(t("museRegister.startup.accepted"));
      else if (data.state === "awaiting_otp") toast.success(t("museRegister.resent"));
    },
    onError: (error: Error) => toast.error(error.message),
  });
  const cancelMutation = useMutation({
    ...privateMutation,
    mutationFn: () => (session?.kind === "login" ? cancelMuseLogin : cancelMuseRegistration)(sessionId as string),
    onSuccess: (data) => { cacheSession(data); if (data.state === "cancelled") toast.success(t(data.kind === "login" ? "museRegister.states.cancelled" : "museRegister.cancelled")); },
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

  const active = Boolean(sessionId) && !expired && !terminalStates.has(currentSession?.state ?? "");
  const batchActive = Boolean(batchId) && !unavailable(batchQuery.error) && !terminalBatchStates.has(batch?.state ?? "");
  const submitting = loginMutation.isPending || otpMutation.isPending || resendMutation.isPending || cancelMutation.isPending;
  const starting = domainLoginMutation.isPending || nextRebind.isPending || startMutation.isPending || rebindMutation.isPending || batchStartMutation.isPending;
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
  // A task restored from Recent may belong to a different account than
  // the last draft. Do not present that draft as the active account.
  if (mode === "rebind" && session?.kind === "rebind" && session.accountId && String(session.accountId) !== rebindAccountId) {
    setRebindAccountId(String(session.accountId));
  }
  // Follow-ups are separate tasks. Keep the parent's outcome visible and
  // never auto-submit or replace another active rebind.
  const childId = registration.data?.nextSessionId;
  const bindingBusy = Boolean(taskIds.rebind) && !unavailable(binding.error) && !terminalStates.has(binding.data?.state ?? "");
  if (mode === "register" && childId && !taskIds.rebind && childId !== taskIds.register) {
    setSessionId(childId, "rebind");
  }

  const handleDomainLogin = () => {
    if (!validLoginEmail || invalidRoute || busy) return;
    domainLoginMutation.mutate({ email: loginEmail.trim(), emailProvider: loginChannel, proxyProfileId: proxyProfileId || "0" },
      { onSuccess: showSession, onSettled: domainLoginMutation.reset });
  };
  const handleStart = () => {
    if (cannotRegister || invalidRoute) return;
    if (reviewMode) {
      if (selectedReview) handleReviewLogin(selectedReview.id, selectedReview.accountId);
      return;
    }
    if (!manual && autoRebind && rebind.provider === "manual" && !rebindInput.newEmail) {
      toast.error(t("museRegister.newEmailRequired"));
      return;
    }
    startMutation.mutate({
      emailProvider: manual ? "manual" : "gmail", email: manual ? gmail.trim() : undefined,
      emailPoolId: manual || poolId === "auto" ? undefined : Number(poolId),
      ...taskOptions, autoRebind: !manual && autoRebind ? rebindInput : undefined,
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

  const handleReviewLogin = (id: number, accountId?: number) => {
    if (!Number.isSafeInteger(id) || id < 1 || (accountId !== undefined && !Number.isSafeInteger(accountId))) { toast.error(t("museRegister.invalidId")); return; }
    setMode("register");
    setManual(false);
    setPoolId(`review:${id}`);
    startMutation.mutate({
      reviewLogin: true, loginAccountId: accountId, emailProvider: "gmail", emailPoolId: id, proxyProfileId: proxyProfileId || "0",
    }, { onSuccess: (data) => { setPoolId("auto"); showSession(data); }, onSettled: startMutation.reset });
  };

  const handleNextRebind = () => {
    if (!afterLogin || nextRebind.isPending || invalidDomain) return;
    if (rebind.provider === "manual" && !rebindInput.newEmail) { toast.error(t("museRegister.newEmailRequired")); return; }
    nextRebind.mutate({ ...rebindInput, accountId: afterLogin.id });
  };

  const handleStartRebind = () => {
    if (!accountReady) { toast.error(t("museRegister.accountRequired")); return; }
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
          <TabsList className="grid h-auto w-full min-w-max grid-cols-4 gap-0.5 p-1 max-sm:rounded-xl sm:w-fit sm:grid-cols-7 sm:gap-1">
            <TabsTrigger value="register" className="h-8 px-1 text-xs sm:px-4" disabled={acting}>{t("museRegister.modeRegister")}</TabsTrigger>
            <TabsTrigger value="login" className="h-8 px-1 text-xs sm:px-4" disabled={acting}>{t("museRegister.modeLogin")}</TabsTrigger>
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
          setSessionId(task.id, task.type);
          void queryClient.invalidateQueries({ queryKey: ["muse-registration", task.id] });
        }
      }} />
      </div>
      <div className={`grid gap-4 xl:grid-cols-[minmax(0,1fr)_minmax(0,1.05fr)] ${mode === "pool" || mode === "stats" || mode === "records" ? "hidden" : ""}`}>
        <section className="min-w-0 rounded-xl border border-border/70 bg-card p-4">
          <div className="mb-3 flex flex-wrap items-center gap-2">
            {domainLogin ? <LogIn className="h-4 w-4" /> : <UserPlus className="h-4 w-4 text-primary" />}
            <h2 className="text-sm font-medium">{domainLogin ? t("museRegister.domainLoginTitle") : mode === "rebind" ? t("museRegister.rebindTitle") : mode === "batch" ? t("museRegister.batchTitle") : reviewMode ? t("museRegister.reviewLogin") : t("museRegister.formTitle")}</h2>
          </div>
          <fieldset disabled={busy} className={`grid min-w-0 gap-3 sm:grid-cols-2 ${reviewMode ? "sm:[&>*]:col-span-2" : ""}`}>
            {domainLogin && <>
              <DomainLoginPicker value={active && session?.kind === "login" ? session.email ?? loginEmail : loginEmail}
                onChange={(email) => { setLoginEmail(email); setSessionId(null); setStartError(undefined); }} disabled={busy} />
              <div className="min-w-0 space-y-1.5">
                <Label htmlFor="muse-login-channel">{t("museRegister.loginChannel")}</Label>
                <Select value={loginChannel} onValueChange={(v: "auto" | "manual") => setLoginChannel(v)} disabled={busy}>
                  <SelectTrigger id="muse-login-channel" className="w-full"><SelectValue /></SelectTrigger>
                  <SelectContent>
                    <SelectItem value="auto">{t("museRegister.loginAuto")}</SelectItem>
                    <SelectItem value="manual">{t("museRegister.providers.manual")}</SelectItem>
                  </SelectContent>
                </Select>
              </div>
            </>}
            {mode === "rebind" ? (
              <>
                <div className="space-y-1.5 sm:col-span-2">
                  <div className="flex items-center justify-between gap-2">
                    <Label htmlFor="muse-rebind-account">{t("museRegister.rebindAccount")}</Label>
                    {accountReady && <CheckBindingButton accountId={rebindAccountId} />}
                  </div>
                  <AccountPicker value={selectedAccount?.id ?? ""}
                    label={selectedAccount ? `${selectedAccount.email || selectedAccount.name} · ${selectedAccount.id}` : rebindLookup.isFetching ? t("common.loading") : undefined}
                    onChange={(id) => {
                    setStartError(undefined);
                    setRebindAccountId(id);
                    setSessionId(null);
                    if (searchParams.has("accountId")) setMode("rebind");
                  }} />
                  {accountMissing && <p role="alert" className="text-xs leading-5 text-destructive">{t("museRegister.rebindMissing", { id: validRebindId ? rebindAccountId : "—" })}</p>}
                  {rebindLookup.isError && <div role="alert" className="flex items-center gap-2 text-xs text-destructive">
                    {t("museRegister.rebindLookupFailed")}
                    <Button variant="link" size="sm" type="button" className="h-auto p-0" onClick={() => void rebindLookup.refetch()}>{t("common.retry")}</Button>
                  </div>}
                </div>
                <RebindEmailFields draft={rebind} domains={domains} onChange={setRebindDraft} />
                <RebindEgressNode value={rebindNodeId} onChange={setRebindNodeId} />
              </>
            ) : null}
            {mode === "register" && (
              <div className="flex items-center gap-1 rounded-lg bg-muted p-1 sm:col-span-2">
                {([false, true] as const).map((isManual) => (
                  <Button key={String(isManual)} type="button" variant="ghost" aria-pressed={manual === isManual}
                    className="flex-1 rounded-md text-muted-foreground aria-pressed:bg-background aria-pressed:text-foreground aria-pressed:shadow-sm"
                    onClick={() => { if (manual !== isManual) { setManual(isManual); setPoolId("auto"); setStartError(undefined); } }}>
                    {t(isManual ? "museRegister.manualGmail" : "museRegister.gmailPoolMode")}
                  </Button>
                ))}
              </div>
            )}
            {mode === "register" && manual && (
              <div className="min-w-0 space-y-1.5">
                <Label htmlFor="muse-manual-email">Gmail</Label>
                <Input type="email" id="muse-manual-email" autoComplete="off" spellCheck={false} maxLength={254}
                  placeholder="name@gmail.com" value={gmail} onChange={(event) => setGmail(event.target.value)} />
              </div>
            )}
            {mode === "register" && !manual && (
              <div className="min-w-0 space-y-1.5">
                <div className="flex items-center justify-between gap-2">
                  <Label htmlFor="muse-reg-gmail">{t(reviewMode ? "museRegister.reviewAddress" : "museRegister.gmailAddress")}</Label>
                  <Button type="button" variant="link" className="h-auto px-0 text-xs" onClick={() => setMode("pool")}>{t("museRegister.managePool")}</Button>
                </div>
                <GmailPicker value={poolId} onChange={(id) => { setPoolId(id); setSessionId(null); setStartError(undefined); }} disabled={busy}
                  selected={active ? undefined : selectedReview} preferReview={!!reviewId || (!availableCount && reviewCount > 0)}
                  label={active && session?.kind === "register" && session.email ? session.email : selectionQuery.isPending ? t("common.loading")
                    : selectionQuery.isError ? t("museRegister.poolFailed") : unavailableSelection ? t("museRegister.poolUnavailable")
                    : selectedAddress?.email ?? (availableCount ? t("museRegister.poolAuto", { count: availableCount })
                      : reviewCount ? t("museRegister.chooseReview", { count: reviewCount }) : t("museRegister.noGmail"))} />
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
            {(registrationMode || domainLogin) && (
              <RegistrationProxy login={domainLogin} value={proxyProfileId} onChange={(id) => {
                if (id === proxyProfileId) return;
                setProxyProfileId(id);
                setBackupProxyIds([]);
                setAutoRotateProxy(false);
              }} />
            )}
            {domainLogin && !busy && <p className="text-xs leading-5 text-muted-foreground sm:col-span-2">
              {t(loginEmail && !validLoginEmail ? "museRegister.invalidDomainEmail" : "museRegister.domainLoginHelp")}
            </p>}
            {mode === "register" && !busy && (
              <div className="-mt-1 flex items-center gap-2 text-xs leading-5 text-muted-foreground sm:col-span-2">
                {manual ? t("museRegister.manualGmailHelp") : selectionQuery.isError ? <><span role="alert">{t("museRegister.poolFailed")}</span>
                  <Button type="button" variant="link" className="h-auto p-0" onClick={() => void selectionQuery.refetch()}>{t("common.retry")}</Button></>
                  : selectionQuery.isPending ? <Spinner />
                  : unavailableSelection ? t("museRegister.poolUnavailable")
                  : selectedReview?.accountId ? t("museRegister.reviewBound", { id: selectedReview.accountId })
                  : selectedReview ? t("museRegister.reviewLoginHelp")
                  : reviewMode ? t("museRegister.onlyReview")
                  : !availableCount ? t("museRegister.addGmailHelp") : t("museRegister.poolHint")}
              </div>
            )}
            {mode === "register" && !reviewMode ? (
              <>
                {backupOptions}
                {!manual && !afterLogin && <div className="sm:col-span-2 rounded-lg border border-border/70 bg-secondary/15 p-3">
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
                </div>}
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
            {registrationMode && !reviewMode && (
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
          {reviewMode && selectedReview && !busy && <p className="mt-3 text-sm font-medium">
            {t(selectedReview.accountId ? "museRegister.existingPrompt" : "museRegister.reviewPrompt")}
          </p>}
          <div className="mt-4 flex flex-wrap items-center gap-2">
            <Button onClick={domainLogin ? handleDomainLogin : mode === "batch" ? handleStartBatch : mode === "rebind" ? handleStartRebind : handleStart} disabled={busy || (mode === "rebind" && !accountReady) || (domainLogin && !validLoginEmail) || invalidDomain || invalidRoute || inviteCodes?.length === 0 || (mode === "register" && cannotRegister)}>
              {starting ? <Spinner /> : <Send />}
              {domainLogin ? t("museRegister.loginSend") : mode === "batch" ? t("museRegister.startBatch") : mode === "rebind" ? t("museRegister.startRebind") : reviewMode ? t("museRegister.continueLogin") : manual ? t("museRegister.sendGmailCode") : t("museRegister.start")}
            </Button>
            {reviewMode && reviewId && !busy && <Button variant="outline" onClick={() => { setPoolId("auto"); setStartError(undefined); }}>{t("common.cancel")}</Button>}
            {starting && <span role="status" className="text-xs text-muted-foreground">{t("museRegister.creatingTask")}</span>}
            {mode !== "batch" && active && session && !["awaiting_login", "awaiting_account_selection"].includes(session.state) ? (
              <Button variant="outline" onClick={() => cancelMutation.mutate(undefined, { onSettled: cancelMutation.reset })} disabled={submitting || !canAct(session, "cancel")}>
                <XCircle />{t("museRegister.cancel")}
              </Button>
            ) : null}
          </div>
        </section>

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
        <section className={`min-w-0 rounded-xl border border-border/70 bg-card p-4 ${mode === "batch" ? "hidden" : ""}`}>
          <div className="mb-3 flex flex-wrap items-center gap-2">
            <RefreshCw className="h-4 w-4 text-primary" />
            <h2 className="text-sm font-medium">{t(session?.kind === "login" || (domainLogin && !session) ? "museRegister.loginProgress" : session?.kind === "rebind" || mode === "rebind" ? "museRegister.rebindSession" : "museRegister.sessionTitle")}</h2>
            {session?.bindingReview ? (
              <Badge variant="outline" className="text-amber-700 dark:text-amber-400">{t("museRegister.poolFilters.review")}</Badge>
            ) : unregistered ? <Badge variant="secondary">{t("museRegister.unregistered")}</Badge> : completedResult && completedResult !== "success" ? (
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
            <SessionDetails key={session.sessionId} session={session}
              onOpenChild={childId && session.kind === "register" ? () => {
                setSessionId(childId, "rebind");
                if (session.accountId) setRebindAccountId(String(session.accountId));
                setMode("rebind");
              } : undefined}
              bindingBusy={bindingBusy} onPrepareRegistration={prepareRegistration} submitting={submitting} pending={otpMutation.isPending}
              onSelectAccount={(metaAccountId) => otpMutation.mutate({ metaAccountId }, { onSettled: otpMutation.reset })}
              onLogin={() => loginMutation.mutate(session.sessionId, { onSettled: loginMutation.reset })}
              onCancel={() => cancelMutation.mutate(undefined, { onSettled: cancelMutation.reset })}
              onRebind={(id) => {
                nextRebind.reset();
                setRebindDraft({ ...emptyRebind, deleteOld: false });
                setAfterLogin({ id, email: session.result?.email || session.email || "" });
              }}
              onSubmit={(code) => otpMutation.mutate(code, { onSettled: otpMutation.reset })}
              onResend={() => resendMutation.mutate(undefined, { onSettled: resendMutation.reset })} />
          )}
        </section>
      </div>
      <Dialog open={!!afterLogin} onOpenChange={(open) => { if (!open && !nextRebind.isPending) setAfterLogin(undefined); }}>
        {afterLogin && <DialogContent className="max-h-[90vh] overflow-y-auto sm:max-w-lg">
          <DialogHeader>
            <DialogTitle>{t("museRegister.modeRebind")}</DialogTitle>
            <DialogDescription className="break-all">#{afterLogin.id} · {afterLogin.email}</DialogDescription>
          </DialogHeader>
          <fieldset disabled={nextRebind.isPending} className="grid min-w-0 gap-3 sm:grid-cols-2">
            <RebindEmailFields draft={rebind} domains={domains} onChange={setRebindDraft} />
          </fieldset>
          {nextRebind.error && <p role="alert" className="text-sm text-destructive">{nextRebind.error.message}</p>}
          <DialogFooter>
            <Button variant="outline" disabled={nextRebind.isPending} onClick={() => setAfterLogin(undefined)}>{t("common.cancel")}</Button>
            <Button disabled={nextRebind.isPending || invalidDomain} onClick={handleNextRebind}>
              {nextRebind.isPending && <Spinner />}{t("museRegister.startRebind")}
            </Button>
          </DialogFooter>
        </DialogContent>}
      </Dialog>
      {mode === "pool" ? <MuseEmailPoolPanel onLogin={handleReviewLogin} loginDisabled={busy}
        loginRoute={proxyProfileId ? primaryProfileQuery.data?.name : t("museRegister.direct")} /> : null}
      {mode === "records" && <RegistrationRecords />}
      {mode === "stats" && <RegistrationStats />}
    </div>
  );
}
