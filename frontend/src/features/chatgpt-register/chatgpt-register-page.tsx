import { RefreshCw, Repeat, UserPlus, XCircle } from "lucide-react";
import { useEffect, useRef, useState } from "react";
import { useTranslation } from "react-i18next";

import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Spinner } from "@/components/ui/spinner";
import { Switch } from "@/components/ui/switch";
import { EgressProxyProfiles, ProxyProfilePicker } from "@/features/settings/egress-proxy-profiles";
import {
  cancelChatGPTBatch,
  cancelChatGPTRegistration,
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
};

export function ChatGPTRegisterPage() {
  const { t } = useTranslation();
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
  const [error, setError] = useState("");
  const [autoStatus, setAutoStatus] = useState<ChatGPTAutoReplenishStatus | null>(null);
  const [autoForm, setAutoForm] = useState<ChatGPTAutoReplenishSettings>(defaultAutoForm);
  const [autoBusy, setAutoBusy] = useState(false);
  const [autoError, setAutoError] = useState("");
  const logsRef = useRef<HTMLDivElement | null>(null);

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
      const batchCount = Math.max(1, Math.min(50, Math.floor(count) || 1));
      const input = {
        emailProvider: provider,
        email: batchCount > 1 ? undefined : email.trim() || undefined,
        domain: provider === "omnimail" ? domain.trim() || undefined : undefined,
        proxyProfileId: proxyProfileId || undefined,
        loginExisting,
        firstName: firstName.trim() || undefined,
        lastName: lastName.trim() || undefined,
      };
      if (batchCount > 1) {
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

  const active = Boolean(task && !terminalStates.has(task.state));
  const batchActive = batch?.state === "running";
  return (
    <div className="space-y-6">
      <div>
        <h1 className="text-2xl font-semibold tracking-tight">{t("chatgptRegister.title")}</h1>
        <p className="mt-1 text-sm text-muted-foreground">{t("chatgptRegister.description")}</p>
      </div>

      <section className="rounded-lg border bg-card shadow-sm">
        <div className="p-6 pb-3">
          <div className="flex items-center gap-2 text-base font-semibold"><UserPlus className="size-4" />{t("chatgptRegister.startTitle")}</div>
          <div className="text-sm text-muted-foreground">{t("chatgptRegister.startDescription")}</div>
        </div>
        <div className="grid gap-4 p-6 pt-0 md:grid-cols-2">
          <div className="space-y-1.5">
            <Label htmlFor="chatgpt-reg-provider">{t("chatgptRegister.emailProvider")}</Label>
            <select id="chatgpt-reg-provider" className="h-9 w-full rounded-md border bg-background px-3 text-sm" value={provider} onChange={(e) => setProvider(e.target.value)}>
              {(options?.emailProviders ?? ["omnimail", "icloud", "manual"]).map((item) => <option key={item} value={item}>{t(`chatgptRegister.providers.${item}`, { defaultValue: item })}</option>)}
            </select>
            {options && !options.omniMailConfigured && <p className="text-xs text-amber-600">{t("chatgptRegister.omniMailNotConfigured")}</p>}
            {provider === "icloud" && <p className="text-xs text-muted-foreground">{t("chatgptRegister.iCloudHint")}</p>}
            {provider === "icloud" && options && options.omniMailConfigured && !options.iCloudConfigured && <p className="text-xs text-amber-600">{t("chatgptRegister.iCloudNotConfigured")}</p>}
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
          <div className="space-y-1.5">
            <Label htmlFor="chatgpt-reg-count">{t("chatgptRegister.count")}</Label>
            <Input id="chatgpt-reg-count" type="number" min={1} max={50} value={count} onChange={(e) => setCount(Number(e.target.value) || 1)} />
            <p className="text-xs text-muted-foreground">{t("chatgptRegister.countHint")}</p>
          </div>
          <div className="space-y-1.5">
            <Label htmlFor="chatgpt-reg-email">{t("chatgptRegister.email")}</Label>
            <Input id="chatgpt-reg-email" value={email} disabled={count > 1} onChange={(e) => setEmail(e.target.value)} placeholder={provider === "manual" ? "name@example.com" : t("chatgptRegister.emailPlaceholder")} />
          </div>
          <div className="flex items-start justify-between gap-4 rounded-md border p-3 md:col-span-2">
            <div className="space-y-1">
              <Label htmlFor="chatgpt-reg-login-existing">{t("chatgptRegister.loginExisting")}</Label>
              <p className="text-xs text-muted-foreground">{t("chatgptRegister.loginExistingHint")}</p>
            </div>
            <Switch id="chatgpt-reg-login-existing" checked={loginExisting} onCheckedChange={setLoginExisting} />
          </div>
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
          <div className="flex items-end md:col-span-2">
            <Button onClick={() => void start()} disabled={busy || active || batchActive}>
              {busy ? <Spinner /> : <UserPlus />}{t("chatgptRegister.start")}
            </Button>
          </div>
        </div>
      </section>

      {error ? <div className="rounded-lg border border-destructive/40 bg-destructive/5 p-3 text-sm text-destructive">{error}</div> : null}

      {batch ? <section className="rounded-lg border bg-card shadow-sm">
        <div className="flex flex-row items-center justify-between gap-3 p-6 pb-3">
          <div>
            <div className="flex items-center gap-2 text-base font-semibold"><UserPlus className="size-4" />{t("chatgptRegister.batchTitle")}</div>
            <div className="text-sm text-muted-foreground">{batch.id}{batch.auto ? ` · ${t("chatgptRegister.autoBadge")}` : ""}</div>
          </div>
          {batchActive ? <Button variant="outline" size="sm" onClick={() => void cancelCurrentBatch()} disabled={busy}><XCircle />{t("common.cancel")}</Button> : null}
        </div>
        <div className="space-y-4 p-6 pt-0">
          {(() => {
            const finished = batch.succeeded + batch.failed + batch.cancelled;
            const progress = batch.total > 0 ? Math.min(100, Math.round(finished / batch.total * 100)) : 0;
            const successRate = batch.total > 0 ? Math.round(batch.succeeded / batch.total * 100) : 0;
            return <div className="space-y-1.5">
              <div className="flex items-center justify-between text-xs text-muted-foreground">
                <span>{t("chatgptRegister.batchProgress")}</span>
                <span>{progress}% · {t("chatgptRegister.batchSuccessRate")} {successRate}%</span>
              </div>
              <div className="h-2 overflow-hidden rounded-full bg-muted">
                <div className="h-full bg-primary transition-all" style={{ width: `${progress}%` }} />
              </div>
            </div>;
          })()}
          <div className="grid grid-cols-3 gap-2 text-sm md:grid-cols-6">
            {[
              [t("chatgptRegister.batchTotal"), batch.total],
              [t("chatgptRegister.batchRunning"), batch.running],
              [t("chatgptRegister.batchPending"), batch.pending],
              [t("chatgptRegister.batchSucceeded"), batch.succeeded],
              [t("chatgptRegister.batchFailed"), batch.failed],
              [t("chatgptRegister.batchCancelled"), batch.cancelled],
            ].map(([label, value]) => <div key={String(label)} className="rounded-md border p-2">
              <div className="text-xs text-muted-foreground">{label}</div>
              <div className="text-lg font-semibold">{value}</div>
            </div>)}
          </div>
          <div className="space-y-1.5">
            {batch.items.length === 0 ? <div className="text-sm text-muted-foreground">{t("common.loading")}</div> : batch.items.map((item) => <button key={item.id} type="button" onClick={() => setTask(item)} className="flex w-full items-center justify-between gap-3 rounded-md border px-3 py-2 text-left text-sm hover:bg-muted/50">
              <span className="min-w-0 flex-1">
                <span className="block truncate">{item.email || item.id}</span>
                <span className="block truncate text-xs text-muted-foreground">{item.step}{item.error ? ` · ${item.error}` : ""}</span>
              </span>
              <span className="shrink-0 text-xs">{item.state}</span>
            </button>)}
          </div>
        </div>
      </section> : null}

      {task ? <section className="rounded-lg border bg-card shadow-sm">
        <div className="flex flex-row items-center justify-between gap-3 p-6 pb-3">
          <div>
            <div className="text-base font-semibold">{t("chatgptRegister.taskTitle")}</div>
            <div className="text-sm text-muted-foreground">{task.email || task.id}</div>
          </div>
          {active ? <Button variant="outline" size="sm" onClick={() => void cancel()} disabled={busy}><XCircle />{t("common.cancel")}</Button> : null}
        </div>
        <div className="space-y-4 p-6 pt-0">
          <div className="flex flex-wrap items-center gap-3 text-sm">
            <span className="rounded-full border px-2.5 py-0.5 font-medium">{task.state}</span>
            <span className="text-muted-foreground">{task.step}</span>
            {task.accountId ? <span>{t("chatgptRegister.accountId")}: {task.accountId}</span> : null}
            {task.plan ? <span>{t("chatgptRegister.plan")}: {task.plan}</span> : null}
            <span>{t("chatgptRegister.taskDuration")}: {Math.max(0, Math.round((new Date(task.updatedAt).getTime() - new Date(task.createdAt).getTime()) / 1000))}s</span>
          </div>
          {task.error ? <p className="rounded-md bg-destructive/10 p-2 text-sm text-destructive">{task.error}</p> : null}
          {task.state === "waiting_otp" && task.emailProvider === "manual" ? <div className="flex gap-2">
            <Input value={otp} onChange={(e) => setOtp(e.target.value)} placeholder={t("chatgptRegister.otpPlaceholder")} />
            <Button onClick={() => void submitOTP()} disabled={busy || !otp.trim()}>{t("chatgptRegister.submitOtp")}</Button>
          </div> : null}
          <div className="space-y-1.5">
            <div className="text-xs font-medium text-muted-foreground">{t("chatgptRegister.taskLogs")} ({task.logs.length})</div>
            <div ref={logsRef} className="max-h-64 overflow-auto rounded-md bg-muted/40 p-3 font-mono text-xs leading-5">
              {task.logs.length ? task.logs.map((line, index) => <div key={`${index}-${line}`}>{line}</div>) : <span className="text-muted-foreground">{t("common.loading")}</span>}
            </div>
          </div>
        </div>
      </section> : null}

      <section className="rounded-lg border bg-card shadow-sm">
        <div className="p-6 pb-3">
          <div className="flex items-center gap-2 text-base font-semibold"><Repeat className="size-4" />{t("chatgptRegister.autoTitle")}</div>
          <div className="text-sm text-muted-foreground">{t("chatgptRegister.autoDescription")}</div>
        </div>
        <div className="space-y-4 p-6 pt-0">
          <div className="flex flex-wrap items-center gap-3">
            <Switch checked={autoForm.enabled} onCheckedChange={(checked) => setAutoForm((prev) => ({ ...prev, enabled: checked }))} />
            <Label>{t("chatgptRegister.autoEnabled")}</Label>
            {autoStatus ? <span className="text-sm text-muted-foreground">{t("chatgptRegister.autoStatus", { available: autoStatus.available, total: autoStatus.total, active: autoStatus.active })}</span> : null}
          </div>
          <div className="grid gap-4 md:grid-cols-3">
            <div className="space-y-1.5">
              <Label htmlFor="chatgpt-auto-target">{t("chatgptRegister.autoTarget")}</Label>
              <Input id="chatgpt-auto-target" type="number" min={1} value={autoForm.targetAvailable} onChange={(e) => setAutoForm((prev) => ({ ...prev, targetAvailable: Number(e.target.value) || 0 }))} />
            </div>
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
              <select id="chatgpt-auto-provider" className="h-9 w-full rounded-md border bg-background px-3 text-sm" value={autoForm.emailProvider} onChange={(e) => setAutoForm((prev) => ({ ...prev, emailProvider: e.target.value }))}>
                {["omnimail", "icloud"].map((item) => <option key={item} value={item}>{t(`chatgptRegister.providers.${item}`, { defaultValue: item })}</option>)}
              </select>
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
            <div className="flex items-start justify-between gap-4 rounded-md border p-3 md:col-span-3">
              <div className="space-y-1">
                <Label htmlFor="chatgpt-auto-login-existing">{t("chatgptRegister.loginExisting")}</Label>
                <p className="text-xs text-muted-foreground">{t("chatgptRegister.loginExistingHint")}</p>
              </div>
              <Switch id="chatgpt-auto-login-existing" checked={autoForm.loginExisting === true} onCheckedChange={(checked) => setAutoForm((prev) => ({ ...prev, loginExisting: checked }))} />
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="chatgpt-auto-domain">{t("chatgptRegister.domain")}</Label>
              <Input id="chatgpt-auto-domain" value={autoForm.domain || ""} onChange={(e) => setAutoForm((prev) => ({ ...prev, domain: e.target.value }))} placeholder={t("chatgptRegister.domainPlaceholder")} />
            </div>
          </div>
          {autoStatus?.lastAction ? <p className="text-sm text-muted-foreground">{autoStatus.lastAction}</p> : null}
          {autoStatus?.lastError || autoError ? <p className="rounded-md bg-destructive/10 p-2 text-sm text-destructive">{autoError || autoStatus?.lastError}</p> : null}
          <Button onClick={() => void saveAutoReplenish()} disabled={autoBusy}>
            {autoBusy ? <Spinner /> : <Repeat />}{t("chatgptRegister.autoSave")}
          </Button>
        </div>
      </section>

      {recent.length > 1 ? <section className="rounded-lg border bg-card shadow-sm">
        <div className="p-6 pb-3"><div className="flex items-center gap-2 text-base font-semibold"><RefreshCw className="size-4" />{t("chatgptRegister.recentTitle")}</div></div>
        <div className="space-y-2 p-6 pt-0">
          {recent.slice(0, 20).map((item) => <button key={item.id} type="button" onClick={() => setTask(item)} className="flex w-full items-center justify-between gap-3 rounded-md border px-3 py-2 text-left text-sm hover:bg-muted/50">
            <span className="truncate">{item.email || item.id}</span>
            <span className="shrink-0 text-xs text-muted-foreground">{item.state} · {item.step}</span>
          </button>)}
        </div>
      </section> : null}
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
