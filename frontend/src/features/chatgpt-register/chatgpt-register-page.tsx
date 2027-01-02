import { Activity, AlertCircle, CheckCircle2, Clock3, History, ListChecks, RefreshCw, Repeat, Trash2, UserPlus, Users, XCircle } from "lucide-react";
import { useEffect, useRef, useState } from "react";
import { useTranslation } from "react-i18next";

import { AlertDialog, AlertDialogCancel, AlertDialogContent, AlertDialogDescription, AlertDialogFooter, AlertDialogHeader, AlertDialogTitle } from "@/components/ui/alert-dialog";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Spinner } from "@/components/ui/spinner";
import { Switch } from "@/components/ui/switch";
import { Tabs, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { toast } from "sonner";
import { ICloudAliasSync } from "@/features/muse-register/icloud-alias-sync";
import { EgressProxyProfiles, ProxyProfilePicker } from "@/features/settings/egress-proxy-profiles";
import {
  cancelChatGPTBatch,
  cancelChatGPTRegistration,
  clearChatGPTRecords,
  getChatGPTAutoReplenish,
  getChatGPTBatch,
  getChatGPTRegistration,
  getChatGPTRegistrationOptions,
  listChatGPTRegistrations,
  startChatGPTBatch,
  startChatGPTRegistration,
  submitChatGPTRegistrationOTP,
  updateChatGPTAutoReplenish,
  type ChatGPTAutoReplenishSettings,
  type ChatGPTAutoReplenishStatus,
  type ChatGPTBatchView,
  type ChatGPTRegistrationOptions,
  type ChatGPTRegistrationView,
} from "./chatgpt-register-api";

const terminalStates = new Set(["done", "failed", "cancelled"]);
const defaultAutoForm: ChatGPTAutoReplenishSettings = {
  enabled: false, targetAvailable: 10, batchSize: 5, intervalSeconds: 60, emailProvider: "omnimail", loginExisting: false,
  basis: "accounts", targetImageQuota: 10, imageQuotaPerAccount: 2,
};

type PageMode = "single" | "batch" | "auto" | "records";

const stateVariant: Record<string, "default" | "secondary" | "destructive" | "outline"> = {
  done: "default", failed: "destructive", cancelled: "outline", waiting_otp: "secondary",
};

function stateLabel(t: (key: string, options?: Record<string, unknown>) => string, state: string): string {
  return t(`chatgptRegister.states.${state}`, { defaultValue: state });
}

function durationSeconds(task: ChatGPTRegistrationView): number {
  return Math.max(0, Math.round((new Date(task.updatedAt).getTime() - new Date(task.createdAt).getTime()) / 1000));
}

export function ChatGPTRegisterPage() {
  const { t } = useTranslation();
  const [mode, setMode] = useState<PageMode>("single");
  const [options, setOptions] = useState<ChatGPTRegistrationOptions | null>(null);
  const [proxyLibrary, setProxyLibrary] = useState<{ target: "main" | "auto"; create: boolean } | null>(null);
  const [provider, setProvider] = useState("omnimail");
  const [email, setEmail] = useState("");
  const [domain, setDomain] = useState("");
  const [proxyProfileId, setProxyProfileId] = useState("");
  const [loginExisting, setLoginExisting] = useState(false);
  const [firstName, setFirstName] = useState("");
  const [lastName, setLastName] = useState("");
  const [count, setCount] = useState(1);
  const [task, setTask] = useState<ChatGPTRegistrationView | null>(null);
  const [batch, setBatch] = useState<ChatGPTBatchView | null>(null);
  const [recent, setRecent] = useState<ChatGPTRegistrationView[]>([]);
  const [otp, setOtp] = useState("");
  const [busy, setBusy] = useState(false);
  const [refreshing, setRefreshing] = useState(false);
  const [clearing, setClearing] = useState(false);
  const [clearOpen, setClearOpen] = useState(false);
  const [error, setError] = useState("");
  const [autoStatus, setAutoStatus] = useState<ChatGPTAutoReplenishStatus | null>(null);
  const [autoForm, setAutoForm] = useState<ChatGPTAutoReplenishSettings>(defaultAutoForm);
  const [autoBusy, setAutoBusy] = useState(false);
  const [autoError, setAutoError] = useState("");
  const logsRef = useRef<HTMLDivElement | null>(null);

  async function refreshAll() {
    setRefreshing(true);
    try {
      const [nextOptions, list, status] = await Promise.all([
        getChatGPTRegistrationOptions(),
        listChatGPTRegistrations(),
        getChatGPTAutoReplenish(),
      ]);
      setOptions(nextOptions);
      setProvider((current) => current || nextOptions.defaultEmailProvider || "omnimail");
      setAutoForm((prev) => ({ ...prev, emailProvider: prev.emailProvider || nextOptions.defaultEmailProvider || "omnimail" }));
      setRecent(list.items);
      setTask((prev) => list.items.find((item) => item.id === prev?.id) ?? list.items[0] ?? null);
      setAutoStatus(status);
      setAutoForm(status.settings);
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setRefreshing(false);
    }
  }

  useEffect(() => {
    void getChatGPTRegistrationOptions().then((value) => {
      setOptions(value);
      setProvider(value.defaultEmailProvider || "omnimail");
      setAutoForm((prev) => ({ ...prev, emailProvider: prev.emailProvider || value.defaultEmailProvider || "omnimail" }));
    }).catch((err: unknown) => setError(err instanceof Error ? err.message : String(err)));
    void listChatGPTRegistrations().then((value) => {
      setRecent(value.items);
      if (value.items.length > 0) setTask(value.items[0]);
    }).catch(() => undefined);
    void getChatGPTAutoReplenish().then((status) => {
      setAutoStatus(status);
      setAutoForm(status.settings);
    }).catch(() => undefined);
  }, []);

  useEffect(() => {
    if (!task || terminalStates.has(task.state)) return;
    const timer = window.setInterval(() => {
      void getChatGPTRegistration(task.id).then((value) => {
        setTask(value);
        if (terminalStates.has(value.state)) {
          void listChatGPTRegistrations().then((list) => setRecent(list.items)).catch(() => undefined);
        }
      }).catch(() => undefined);
    }, 1500);
    return () => window.clearInterval(timer);
  }, [task?.id, task?.state]);

  useEffect(() => {
    if (!batch || batch.state !== "running") return;
    const timer = window.setInterval(() => {
      void getChatGPTBatch(batch.id).then((value) => {
        setBatch(value);
        setTask((prev) => {
          if (prev && value.items.some((item) => item.id === prev.id)) return prev;
          return value.items.find((item) => !terminalStates.has(item.state)) ?? value.items[0] ?? prev;
        });
        if (value.state !== "running") {
          void listChatGPTRegistrations().then((list) => setRecent(list.items)).catch(() => undefined);
        }
      }).catch(() => undefined);
    }, 1500);
    return () => window.clearInterval(timer);
  }, [batch?.id, batch?.state]);

  useEffect(() => {
    const el = logsRef.current;
    if (el) el.scrollTop = el.scrollHeight;
  }, [task?.id, task?.logs.length, task?.updatedAt]);

  async function start() {
    setError("");
    setBusy(true);
    try {
      const batchMode = mode === "batch";
      const batchCount = batchMode ? Math.max(1, Math.min(50, Math.floor(count) || 1)) : 1;
      const input = {
        emailProvider: provider,
        email: batchMode ? undefined : email.trim() || undefined,
        domain: provider === "omnimail" ? domain.trim() || undefined : undefined,
        proxyProfileId: proxyProfileId || undefined,
        loginExisting,
        firstName: firstName.trim() || undefined,
        lastName: lastName.trim() || undefined,
      };
      if (batchMode) {
        const created = await startChatGPTBatch({ ...input, count: batchCount });
        setBatch(created);
        setTask(null);
        setOtp("");
      } else {
        const created = await startChatGPTRegistration(input);
        setBatch(null);
        setTask(created);
        setOtp("");
      }
      const list = await listChatGPTRegistrations();
      setRecent(list.items);
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  }

  async function cancel() {
    if (!task) return;
    setBusy(true);
    try {
      await cancelChatGPTRegistration(task.id);
      setTask(await getChatGPTRegistration(task.id));
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  }

  async function cancelCurrentBatch() {
    if (!batch) return;
    setBusy(true);
    try {
      await cancelChatGPTBatch(batch.id);
      setBatch(await getChatGPTBatch(batch.id));
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  }

  async function submitOTP() {
    if (!task || !otp.trim()) return;
    setBusy(true);
    try {
      await submitChatGPTRegistrationOTP(task.id, otp.trim());
      setOtp("");
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  }

  async function saveAutoReplenish() {
    setAutoError("");
    setAutoBusy(true);
    try {
      const status = await updateChatGPTAutoReplenish({
        ...autoForm,
        proxyProfileId: autoForm.proxyProfileId || undefined,
        domain: autoForm.domain?.trim() || undefined,
      });
      setAutoStatus(status);
      setAutoForm(status.settings);
    } catch (err) {
      setAutoError(err instanceof Error ? err.message : String(err));
    } finally {
      setAutoBusy(false);
    }
  }

  async function clearRecords() {
    setClearing(true);
    try {
      const result = await clearChatGPTRecords();
      setClearOpen(false);
      setBatch((current) => current && current.state !== "running" ? null : current);
      await refreshAll();
      toast.success(t("chatgptRegister.clearRecordsDone", { count: result.deleted }));
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setClearing(false);
    }
  }

  async function openTask(item: ChatGPTRegistrationView) {
    setTask(item);
    setError("");
    if (item.batchId) {
      setMode("batch");
      try {
        setBatch(await getChatGPTBatch(item.batchId));
      } catch {
        // keep the selected task visible even if its batch has expired
      }
    } else {
      setMode("single");
    }
  }

  const active = Boolean(task && !terminalStates.has(task.state));
  const batchActive = batch?.state === "running";
  const doneCount = recent.filter((item) => item.state === "done").length;
  const failedCount = recent.filter((item) => item.state === "failed").length;
  const runningCount = Math.max(autoStatus?.active ?? 0, (batch?.running ?? 0) + (active ? 1 : 0));
  const batchFinished = batch ? batch.succeeded + batch.failed + batch.cancelled : 0;
  const batchProgress = batch && batch.total > 0 ? Math.min(100, Math.round((batchFinished / batch.total) * 100)) : 0;
  const batchSuccessRate = batch && batch.total > 0 ? Math.round((batch.succeeded / batch.total) * 100) : 0;

  return (
    <div className="space-y-4">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div>
          <h1 className="text-2xl font-semibold tracking-tight">{t("chatgptRegister.title")}</h1>
          <p className="mt-1 text-sm text-muted-foreground">{t("chatgptRegister.description")}</p>
        </div>
        <Button variant="outline" size="sm" disabled={refreshing} onClick={() => void refreshAll()}>
          {refreshing ? <Spinner /> : <RefreshCw />}{t("common.refresh")}
        </Button>
      </div>

      <div className="grid grid-cols-2 gap-3 lg:grid-cols-4">
        {([
          [t("chatgptRegister.statsAvailable"), autoStatus?.available ?? 0, Users, "text-primary"],
          [t("chatgptRegister.statsTotal"), autoStatus?.total ?? 0, ListChecks, ""],
          [t("chatgptRegister.statsActive"), runningCount, Activity, "text-blue-600 dark:text-blue-400"],
          [t("chatgptRegister.statsRecent"), `${doneCount} / ${failedCount}`, CheckCircle2, doneCount > 0 ? "text-green-600 dark:text-green-400" : ""],
        ] as const).map(([label, value, Icon, color]) => (
          <div key={String(label)} className="rounded-xl border border-border/70 bg-card p-4">
            <div className="flex items-center justify-between gap-2 text-xs text-muted-foreground">
              <span>{label}</span>
              <Icon className="size-4 opacity-70" />
            </div>
            <div className={`mt-1 text-2xl font-semibold tracking-tight tabular-nums ${String(color ?? "")}`}>{value}</div>
          </div>
        ))}
      </div>

      <div className="flex flex-wrap items-center justify-between gap-2">
        <Tabs value={mode} onValueChange={(value) => setMode(value as PageMode)}>
          <TabsList className="grid h-auto w-full min-w-max grid-cols-4 gap-1 p-1 sm:w-fit">
            <TabsTrigger value="single" className="h-8 px-3 text-xs sm:px-4">{t("chatgptRegister.modeSingle")}</TabsTrigger>
            <TabsTrigger value="batch" className="h-8 px-3 text-xs sm:px-4">{t("chatgptRegister.modeBatch")}</TabsTrigger>
            <TabsTrigger value="auto" className="h-8 px-3 text-xs sm:px-4">{t("chatgptRegister.modeAuto")}</TabsTrigger>
            <TabsTrigger value="records" className="h-8 px-3 text-xs sm:px-4">{t("chatgptRegister.modeRecords")}</TabsTrigger>
          </TabsList>
        </Tabs>
        {batch ? <div className="flex items-center gap-2 text-xs text-muted-foreground">
          <Badge variant={batchActive ? "secondary" : "outline"}>{t("chatgptRegister.batchTitle")} · {batch.total}</Badge>
          {batchActive ? <Spinner /> : null}
        </div> : null}
      </div>

      {(mode === "single" || mode === "batch") ? (
        <div className="grid gap-4 xl:grid-cols-[minmax(0,1fr)_minmax(0,1.05fr)]">
          <section className="min-w-0 rounded-xl border border-border/70 bg-card p-4">
            <div className="mb-3 flex items-center gap-2">
              <UserPlus className="size-4 text-primary" />
              <h2 className="text-sm font-medium">{t(mode === "batch" ? "chatgptRegister.batchStartTitle" : "chatgptRegister.startTitle")}</h2>
            </div>
            <fieldset disabled={busy} className="grid min-w-0 gap-3 sm:grid-cols-2">
              <div className="space-y-1.5">
                <Label htmlFor="chatgpt-reg-provider">{t("chatgptRegister.emailProvider")}</Label>
                <select id="chatgpt-reg-provider" className="h-9 w-full rounded-md border border-input bg-background px-3 text-sm" value={provider} onChange={(e) => setProvider(e.target.value)}>
                  {(options?.emailProviders ?? ["omnimail", "icloud", "manual"]).map((item) => <option key={item} value={item}>{t(`chatgptRegister.providers.${item}`, { defaultValue: item })}</option>)}
                </select>
                {options && !options.omniMailConfigured && <p className="text-xs text-amber-600">{t("chatgptRegister.omniMailNotConfigured")}</p>}
                {provider === "icloud" && <p className="text-xs text-muted-foreground">{t("chatgptRegister.iCloudHint")}</p>}
                {provider === "icloud" && options && options.omniMailConfigured && !options.iCloudConfigured && <p className="text-xs text-amber-600">{t("chatgptRegister.iCloudNotConfigured")}</p>}
                {provider === "icloud" && options?.iCloudConfigured && <ICloudAliasSync />}
              </div>
              <div className="min-w-0 space-y-1.5">
                <div className="flex items-center justify-between gap-2">
                  <Label htmlFor="chatgpt-reg-proxy">{t("chatgptRegister.proxy")}</Label>
                  <Button type="button" variant="link" className="h-auto px-0 text-xs" onClick={() => setProxyLibrary({ target: "main", create: false })}>
                    {t("egressProxyProfiles.libraryTitle")}
                  </Button>
                </div>
                <ProxyProfilePicker id="chatgpt-reg-proxy" usage="task" emptyLabel={t("chatgptRegister.direct")} value={proxyProfileId}
                  onChange={setProxyProfileId} onCreate={() => setProxyLibrary({ target: "main", create: true })} />
                <p className="text-xs text-muted-foreground">{t("chatgptRegister.proxyPrecheckHint")}</p>
              </div>
              {mode === "batch" && <div className="space-y-1.5">
                <Label htmlFor="chatgpt-reg-count">{t("chatgptRegister.count")}</Label>
                <Input id="chatgpt-reg-count" type="number" min={1} max={50} value={count} onChange={(e) => setCount(Number(e.target.value) || 1)} />
                <p className="text-xs text-muted-foreground">{t("chatgptRegister.countHint")}</p>
              </div>}
              {mode === "single" && <div className="space-y-1.5">
                <Label htmlFor="chatgpt-reg-email">{t("chatgptRegister.email")}</Label>
                <Input id="chatgpt-reg-email" value={email} onChange={(e) => setEmail(e.target.value)} placeholder={provider === "manual" ? "name@example.com" : t("chatgptRegister.emailPlaceholder")} />
              </div>}
              {mode === "batch" && <div className="flex items-end">
                <p className="text-xs leading-5 text-muted-foreground">{t("chatgptRegister.countHint")}</p>
              </div>}
              {provider === "omnimail" && <div className="space-y-1.5">
                <Label htmlFor="chatgpt-reg-domain">{t("chatgptRegister.domain")}</Label>
                <Input id="chatgpt-reg-domain" value={domain} onChange={(e) => setDomain(e.target.value)} placeholder={t("chatgptRegister.domainPlaceholder")} />
              </div>}
              <div className="space-y-1.5">
                <Label htmlFor="chatgpt-reg-first">{t("chatgptRegister.firstName")}</Label>
                <Input id="chatgpt-reg-first" value={firstName} onChange={(e) => setFirstName(e.target.value)} placeholder="James" />
              </div>
              <div className="space-y-1.5">
                <Label htmlFor="chatgpt-reg-last">{t("chatgptRegister.lastName")}</Label>
                <Input id="chatgpt-reg-last" value={lastName} onChange={(e) => setLastName(e.target.value)} placeholder="Smith" />
              </div>
              <div className="flex items-start justify-between gap-4 rounded-lg border border-border/70 bg-secondary/15 p-3 sm:col-span-2">
                <div className="space-y-1">
                  <Label htmlFor="chatgpt-reg-login-existing">{t("chatgptRegister.loginExisting")}</Label>
                  <p className="text-xs leading-5 text-muted-foreground">{t("chatgptRegister.loginExistingHint")}</p>
                </div>
                <Switch id="chatgpt-reg-login-existing" checked={loginExisting} onCheckedChange={setLoginExisting} />
              </div>
            </fieldset>
            {error ? <div role="alert" className="mt-3 flex items-start gap-2 rounded-lg border border-destructive/30 bg-destructive/5 p-3 text-sm text-destructive">
              <AlertCircle className="mt-0.5 size-4 shrink-0" /><pre className="min-w-0 whitespace-pre-wrap break-all font-mono text-xs leading-5">{error}</pre>
            </div> : null}
            <div className="mt-4 flex flex-wrap items-center gap-2">
              <Button onClick={() => void start()} disabled={busy || active || batchActive}>
                {busy ? <Spinner /> : <UserPlus />}{t(mode === "batch" ? "chatgptRegister.startBatch" : "chatgptRegister.start")}
              </Button>
              {active ? <span role="status" className="text-xs text-muted-foreground">{t("chatgptRegister.taskRunningHint")}</span> : null}
            </div>
          </section>

          <div className="min-w-0 space-y-4">
            <section className="min-w-0 rounded-xl border border-border/70 bg-card p-4">
              <div className="mb-3 flex flex-wrap items-center gap-2">
                <RefreshCw className="size-4 text-primary" />
                <h2 className="text-sm font-medium">{t("chatgptRegister.taskTitle")}</h2>
                {task ? <Badge variant={stateVariant[task.state] ?? "secondary"}>{stateLabel(t, task.state)}</Badge> : null}
                {task ? <span className="text-xs text-muted-foreground">{task.email || task.id}</span> : null}
                {active ? <Button variant="outline" size="sm" className="ml-auto" onClick={() => void cancel()} disabled={busy}><XCircle />{t("common.cancel")}</Button> : null}
              </div>
              {!task ? <p role="status" className="py-10 text-center text-sm text-muted-foreground">{t("chatgptRegister.sessionEmpty")}</p> : (
                <div className="space-y-3">
                  <div className="grid gap-2 text-xs sm:grid-cols-2">
                    <div className="flex items-baseline gap-2"><span className="text-muted-foreground">{t("chatgptRegister.step")}</span><span className="break-all">{task.step}</span></div>
                    <div className="flex items-baseline gap-2"><span className="text-muted-foreground">{t("chatgptRegister.taskDuration")}</span><span>{durationSeconds(task)}s</span></div>
                    {task.accountId ? <div className="flex items-baseline gap-2"><span className="text-muted-foreground">{t("chatgptRegister.accountId")}</span><span className="font-mono">{task.accountId}</span></div> : null}
                    {task.plan ? <div className="flex items-baseline gap-2"><span className="text-muted-foreground">{t("chatgptRegister.plan")}</span><span>{task.plan}</span></div> : null}
                    {task.emailProvider ? <div className="flex items-baseline gap-2"><span className="text-muted-foreground">{t("chatgptRegister.emailProvider")}</span><span>{t(`chatgptRegister.providers.${task.emailProvider}`, { defaultValue: task.emailProvider })}</span></div> : null}
                    <div className="flex items-baseline gap-2"><span className="text-muted-foreground">{t("chatgptRegister.createdAt")}</span><span>{new Date(task.createdAt).toLocaleString()}</span></div>
                  </div>
                  {task.error ? <div role="alert" className="flex items-start gap-2 rounded-lg border border-destructive/30 bg-destructive/5 p-3 text-sm text-destructive">
                    <AlertCircle className="mt-0.5 size-4 shrink-0" />
                    <div className="min-w-0 space-y-1">
                      <div className="text-xs font-medium">{t("chatgptRegister.upstreamError")}</div>
                      <pre className="max-h-56 overflow-auto whitespace-pre-wrap break-all font-mono text-xs leading-5">{task.error}</pre>
                    </div>
                  </div> : null}
                  {task.state === "waiting_otp" && task.emailProvider === "manual" ? <div className="flex gap-2">
                    <Input value={otp} onChange={(e) => setOtp(e.target.value)} placeholder={t("chatgptRegister.otpPlaceholder")} />
                    <Button onClick={() => void submitOTP()} disabled={busy || !otp.trim()}>{t("chatgptRegister.submitOtp")}</Button>
                  </div> : null}
                  <div className="space-y-1.5">
                    <div className="flex items-center justify-between text-xs text-muted-foreground">
                      <span className="inline-flex items-center gap-1.5"><Clock3 className="size-3.5" />{t("chatgptRegister.taskLogs")} ({task.logs.length})</span>
                      {!terminalStates.has(task.state) ? <span className="inline-flex items-center gap-1.5"><Spinner className="size-3" />{t("chatgptRegister.live")}</span> : null}
                    </div>
                    <div ref={logsRef} className="max-h-64 overflow-auto rounded-lg border border-border/60 bg-muted/30 p-3 font-mono text-xs leading-5">
                      {task.logs.length ? task.logs.map((line, index) => <div key={`${index}-${line}`} className="whitespace-pre-wrap break-all py-0.5">{line}</div>) : <span className="text-muted-foreground">{t("common.loading")}</span>}
                    </div>
                  </div>
                </div>
              )}
            </section>

            {batch ? <section className="min-w-0 rounded-xl border border-border/70 bg-card p-4">
              <div className="mb-3 flex flex-wrap items-center gap-2">
                <ListChecks className="size-4 text-primary" />
                <h2 className="text-sm font-medium">{t("chatgptRegister.batchTitle")}</h2>
                <Badge variant={batchActive ? "secondary" : "outline"}>{batch.id}{batch.auto ? ` · ${t("chatgptRegister.autoBadge")}` : ""}</Badge>
                {batchActive ? <Button variant="outline" size="sm" className="ml-auto" onClick={() => void cancelCurrentBatch()} disabled={busy}><XCircle />{t("common.cancel")}</Button> : null}
              </div>
              <div className="space-y-3">
                <div className="space-y-1.5">
                  <div className="flex items-center justify-between text-xs text-muted-foreground">
                    <span>{t("chatgptRegister.batchProgress")}</span>
                    <span>{batchProgress}% · {t("chatgptRegister.batchSuccessRate")} {batchSuccessRate}%</span>
                  </div>
                  <div className="h-2 overflow-hidden rounded-full bg-muted">
                    <div className="h-full bg-primary transition-all" style={{ width: `${batchProgress}%` }} />
                  </div>
                </div>
                <div className="grid grid-cols-3 gap-2 text-sm md:grid-cols-6">
                  {[
                    [t("chatgptRegister.batchTotal"), batch.total],
                    [t("chatgptRegister.batchRunning"), batch.running],
                    [t("chatgptRegister.batchPending"), batch.pending],
                    [t("chatgptRegister.batchSucceeded"), batch.succeeded],
                    [t("chatgptRegister.batchFailed"), batch.failed],
                    [t("chatgptRegister.batchCancelled"), batch.cancelled],
                  ].map(([label, value]) => <div key={String(label)} className="rounded-lg border border-border/60 bg-secondary/15 p-2">
                    <div className="text-xs text-muted-foreground">{label}</div>
                    <div className="text-lg font-semibold tabular-nums">{value}</div>
                  </div>)}
                </div>
                <div className="space-y-1.5">
                  {batch.items.length === 0 ? <div className="py-4 text-center text-sm text-muted-foreground">{t("common.loading")}</div> : batch.items.map((item) => (
                    <button key={item.id} type="button" onClick={() => setTask(item)} className={`flex w-full items-center justify-between gap-3 rounded-lg border px-3 py-2 text-left text-sm transition-colors hover:bg-muted/50 ${task?.id === item.id ? "border-primary/50 bg-primary/5" : "border-border/60"}`}>
                      <span className="min-w-0 flex-1">
                        <span className="block truncate">{item.email || item.id}</span>
                        <span className="block truncate text-xs text-muted-foreground">{item.step}{item.error ? ` · ${item.error}` : ""}</span>
                      </span>
                      <Badge variant={stateVariant[item.state] ?? "secondary"}>{stateLabel(t, item.state)}</Badge>
                    </button>
                  ))}
                </div>
              </div>
            </section> : null}
          </div>
        </div>
      ) : null}

      {mode === "auto" ? (
        <section className="rounded-xl border border-border/70 bg-card p-4">
          <div className="mb-3 flex flex-wrap items-center gap-2">
            <Repeat className="size-4 text-primary" />
            <h2 className="text-sm font-medium">{t("chatgptRegister.autoTitle")}</h2>
            {autoStatus ? <Badge variant="outline">{t("chatgptRegister.autoStatus", { available: autoStatus.available, total: autoStatus.total, active: autoStatus.active })}</Badge> : null}
            {autoStatus && autoForm.basis === "image_quota" ? <Badge variant="outline">{t("chatgptRegister.autoImageQuotaStatus", { remaining: autoStatus.imageQuotaRemaining ?? 0, accounts: autoStatus.imageQuotaAccounts ?? 0 })}</Badge> : null}
          </div>
          <p className="text-sm text-muted-foreground">{t("chatgptRegister.autoDescription")}</p>
          <fieldset disabled={autoBusy} className="mt-4 grid gap-3 sm:grid-cols-2 lg:grid-cols-3">
            <div className="flex items-start justify-between gap-4 rounded-lg border border-border/70 bg-secondary/15 p-3 sm:col-span-2 lg:col-span-3">
              <div className="space-y-1">
                <Label htmlFor="chatgpt-auto-enabled">{t("chatgptRegister.autoEnabled")}</Label>
                <p className="text-xs leading-5 text-muted-foreground">{t("chatgptRegister.autoEnabledHint")}</p>
              </div>
              <Switch id="chatgpt-auto-enabled" checked={autoForm.enabled} onCheckedChange={(checked) => setAutoForm((prev) => ({ ...prev, enabled: checked }))} />
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="chatgpt-auto-basis">{t("chatgptRegister.autoBasis")}</Label>
              <select id="chatgpt-auto-basis" className="h-9 w-full rounded-md border border-input bg-background px-3 text-sm" value={autoForm.basis || "accounts"} onChange={(e) => setAutoForm((prev) => ({ ...prev, basis: e.target.value as "accounts" | "image_quota" }))}>
                <option value="accounts">{t("chatgptRegister.autoBasisAccounts")}</option>
                <option value="image_quota">{t("chatgptRegister.autoBasisImageQuota")}</option>
              </select>
            </div>
            {autoForm.basis === "image_quota" ? <>
              <div className="space-y-1.5">
                <Label htmlFor="chatgpt-auto-image-target">{t("chatgptRegister.autoImageTarget")}</Label>
                <Input id="chatgpt-auto-image-target" type="number" min={1} value={autoForm.targetImageQuota ?? 10} onChange={(e) => setAutoForm((prev) => ({ ...prev, targetImageQuota: Number(e.target.value) || 0 }))} />
              </div>
              <div className="space-y-1.5">
                <Label htmlFor="chatgpt-auto-image-per">{t("chatgptRegister.autoImagePerAccount")}</Label>
                <Input id="chatgpt-auto-image-per" type="number" min={1} max={1000} value={autoForm.imageQuotaPerAccount ?? 2} onChange={(e) => setAutoForm((prev) => ({ ...prev, imageQuotaPerAccount: Number(e.target.value) || 1 }))} />
              </div>
            </> : <div className="space-y-1.5">
              <Label htmlFor="chatgpt-auto-target">{t("chatgptRegister.autoTarget")}</Label>
              <Input id="chatgpt-auto-target" type="number" min={1} value={autoForm.targetAvailable} onChange={(e) => setAutoForm((prev) => ({ ...prev, targetAvailable: Number(e.target.value) || 0 }))} />
            </div>}
            <div className="space-y-1.5">
              <Label htmlFor="chatgpt-auto-batch">{t("chatgptRegister.autoBatchSize")}</Label>
              <Input id="chatgpt-auto-batch" type="number" min={1} max={50} value={autoForm.batchSize} onChange={(e) => setAutoForm((prev) => ({ ...prev, batchSize: Number(e.target.value) || 1 }))} />
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="chatgpt-auto-interval">{t("chatgptRegister.autoInterval")}</Label>
              <Input id="chatgpt-auto-interval" type="number" min={10} max={3600} value={autoForm.intervalSeconds} onChange={(e) => setAutoForm((prev) => ({ ...prev, intervalSeconds: Number(e.target.value) || 60 }))} />
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="chatgpt-auto-provider">{t("chatgptRegister.emailProvider")}</Label>
              <select id="chatgpt-auto-provider" className="h-9 w-full rounded-md border border-input bg-background px-3 text-sm" value={autoForm.emailProvider} onChange={(e) => setAutoForm((prev) => ({ ...prev, emailProvider: e.target.value }))}>
                {["omnimail", "icloud"].map((item) => <option key={item} value={item}>{t(`chatgptRegister.providers.${item}`, { defaultValue: item })}</option>)}
              </select>
              {autoForm.emailProvider === "icloud" && options?.iCloudConfigured && <ICloudAliasSync />}
            </div>
            <div className="min-w-0 space-y-1.5">
              <div className="flex items-center justify-between gap-2">
                <Label htmlFor="chatgpt-auto-proxy">{t("chatgptRegister.proxy")}</Label>
                <Button type="button" variant="link" className="h-auto px-0 text-xs" onClick={() => setProxyLibrary({ target: "auto", create: false })}>
                  {t("egressProxyProfiles.libraryTitle")}
                </Button>
              </div>
              <ProxyProfilePicker id="chatgpt-auto-proxy" usage="task" emptyLabel={t("chatgptRegister.direct")} value={autoForm.proxyProfileId || ""}
                onChange={(value) => setAutoForm((prev) => ({ ...prev, proxyProfileId: value || undefined }))}
                onCreate={() => setProxyLibrary({ target: "auto", create: true })} />
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="chatgpt-auto-domain">{t("chatgptRegister.domain")}</Label>
              <Input id="chatgpt-auto-domain" value={autoForm.domain || ""} onChange={(e) => setAutoForm((prev) => ({ ...prev, domain: e.target.value }))} placeholder={t("chatgptRegister.domainPlaceholder")} />
            </div>
            <div className="flex items-start justify-between gap-4 rounded-lg border border-border/70 bg-secondary/15 p-3 sm:col-span-2 lg:col-span-3">
              <div className="space-y-1">
                <Label htmlFor="chatgpt-auto-login-existing">{t("chatgptRegister.loginExisting")}</Label>
                <p className="text-xs leading-5 text-muted-foreground">{t("chatgptRegister.loginExistingHint")}</p>
              </div>
              <Switch id="chatgpt-auto-login-existing" checked={autoForm.loginExisting === true} onCheckedChange={(checked) => setAutoForm((prev) => ({ ...prev, loginExisting: checked }))} />
            </div>
          </fieldset>
          {autoForm.basis === "image_quota" ? <p className="mt-3 text-xs text-muted-foreground">{t("chatgptRegister.autoImageQuotaHint")}</p> : null}
          {autoStatus?.lastAction ? <p className="mt-3 text-sm text-muted-foreground">{autoStatus.lastAction}</p> : null}
          {autoStatus?.lastError || autoError ? <p role="alert" className="mt-3 rounded-lg bg-destructive/10 p-3 text-sm text-destructive">{autoError || autoStatus?.lastError}</p> : null}
          <div className="mt-4 flex items-center gap-2">
            <Button onClick={() => void saveAutoReplenish()} disabled={autoBusy}>
              {autoBusy ? <Spinner /> : <Repeat />}{t("chatgptRegister.autoSave")}
            </Button>
            <span className="text-xs text-muted-foreground">{t("chatgptRegister.autoPersistHint")}</span>
          </div>
        </section>
      ) : null}

      {mode === "records" ? (
        <section className="rounded-xl border border-border/70 bg-card p-4">
          <div className="mb-3 flex items-center justify-between gap-2">
            <div className="flex items-center gap-2">
              <History className="size-4 text-primary" />
              <h2 className="text-sm font-medium">{t("chatgptRegister.recentTitle")}</h2>
              <Badge variant="outline">{recent.length}</Badge>
            </div>
            <div className="flex items-center gap-2">
              <Button variant="outline" size="sm" className="text-destructive hover:text-destructive" disabled={clearing || recent.length === 0} onClick={() => setClearOpen(true)}>
                {clearing ? <Spinner /> : <Trash2 />}{t("chatgptRegister.clearRecords")}
              </Button>
              <Button variant="ghost" size="sm" disabled={refreshing} onClick={() => void refreshAll()}>
                {refreshing ? <Spinner /> : <RefreshCw />}{t("common.refresh")}
              </Button>
            </div>
          </div>
          {recent.length === 0 ? <p className="py-10 text-center text-sm text-muted-foreground">{t("chatgptRegister.noRecent")}</p> : (
            <div className="space-y-2">
              {recent.slice(0, 100).map((item) => <button key={item.id} type="button" onClick={() => void openTask(item)} className={`flex w-full flex-wrap items-center gap-3 rounded-lg border px-3 py-2.5 text-left text-sm transition-colors hover:bg-muted/50 ${task?.id === item.id ? "border-primary/50 bg-primary/5" : "border-border/60"}`}>
                <span className="min-w-0 flex-1">
                  <span className="block truncate font-medium">{item.email || item.id}</span>
                  <span className="mt-0.5 block truncate text-xs text-muted-foreground">{item.step}{item.error ? ` · ${item.error}` : ""}</span>
                </span>
                {item.batchId ? <Badge variant="outline">{t("chatgptRegister.autoBadge")} #{item.batchIndex ?? "—"}</Badge> : null}
                <Badge variant={stateVariant[item.state] ?? "secondary"}>{stateLabel(t, item.state)}</Badge>
                <span className="w-20 text-right text-xs text-muted-foreground">{durationSeconds(item)}s</span>
                <span className="hidden text-xs text-muted-foreground sm:inline">{new Date(item.createdAt).toLocaleString()}</span>
              </button>)}
            </div>
          )}
        </section>
      ) : null}

      <AlertDialog open={clearOpen} onOpenChange={setClearOpen}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>{t("chatgptRegister.clearRecordsTitle")}</AlertDialogTitle>
            <AlertDialogDescription>{t("chatgptRegister.clearRecordsDescription")}</AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={clearing}>{t("common.cancel")}</AlertDialogCancel>
            <Button variant="destructive" disabled={clearing} onClick={() => void clearRecords()}>
              {clearing ? <Spinner /> : <Trash2 />}{t("chatgptRegister.clearRecords")}
            </Button>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>

      {proxyLibrary && <EgressProxyProfiles open startCreating={proxyLibrary.create}
        onOpenChange={(open) => { if (!open) setProxyLibrary(null); }}
        onCreated={(profile) => {
          if (proxyLibrary.target === "main") setProxyProfileId(profile.id);
          else setAutoForm((prev) => ({ ...prev, proxyProfileId: profile.id }));
          setProxyLibrary(null);
        }} />}
    </div>
  );
}
