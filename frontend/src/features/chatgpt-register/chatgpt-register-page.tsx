import { RefreshCw, UserPlus, XCircle } from "lucide-react";
import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";

import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Spinner } from "@/components/ui/spinner";
import { listEgressProxyProfiles, type EgressProxyProfileDTO } from "@/features/settings/settings-api";
import {
  cancelChatGPTRegistration,
  getChatGPTRegistration,
  getChatGPTRegistrationOptions,
  listChatGPTRegistrations,
  startChatGPTRegistration,
  submitChatGPTRegistrationOTP,
  type ChatGPTRegistrationOptions,
  type ChatGPTRegistrationView,
} from "./chatgpt-register-api";

const terminalStates = new Set(["done", "failed", "cancelled"]);

export function ChatGPTRegisterPage() {
  const { t } = useTranslation();
  const [options, setOptions] = useState<ChatGPTRegistrationOptions | null>(null);
  const [profiles, setProfiles] = useState<EgressProxyProfileDTO[]>([]);
  const [provider, setProvider] = useState("omnimail");
  const [email, setEmail] = useState("");
  const [domain, setDomain] = useState("");
  const [proxyProfileId, setProxyProfileId] = useState("");
  const [firstName, setFirstName] = useState("");
  const [lastName, setLastName] = useState("");
  const [task, setTask] = useState<ChatGPTRegistrationView | null>(null);
  const [recent, setRecent] = useState<ChatGPTRegistrationView[]>([]);
  const [otp, setOtp] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  useEffect(() => {
    void getChatGPTRegistrationOptions().then((value) => {
      setOptions(value);
      setProvider(value.defaultEmailProvider || "omnimail");
    }).catch((err: unknown) => setError(err instanceof Error ? err.message : String(err)));
    void listEgressProxyProfiles({ page: 1, pageSize: 100 }).then((value) => setProfiles(value.items)).catch(() => undefined);
    void listChatGPTRegistrations().then((value) => {
      setRecent(value.items);
      if (value.items.length > 0) setTask(value.items[0]);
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

  async function start() {
    setError("");
    setBusy(true);
    try {
      const created = await startChatGPTRegistration({
        emailProvider: provider,
        email: email.trim() || undefined,
        domain: provider === "omnimail" ? domain.trim() || undefined : undefined,
        proxyProfileId: proxyProfileId || undefined,
        firstName: firstName.trim() || undefined,
        lastName: lastName.trim() || undefined,
      });
      setTask(created);
      setOtp("");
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

  const active = Boolean(task && !terminalStates.has(task.state));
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
          </div>
          <div className="space-y-1.5">
            <Label htmlFor="chatgpt-reg-proxy">{t("chatgptRegister.proxy")}</Label>
            <select id="chatgpt-reg-proxy" className="h-9 w-full rounded-md border bg-background px-3 text-sm" value={proxyProfileId} onChange={(e) => setProxyProfileId(e.target.value)}>
              <option value="">{t("chatgptRegister.direct")}</option>
              {profiles.map((profile) => <option key={profile.id} value={profile.id}>{profile.name}{profile.proxyDisplay ? ` · ${profile.proxyDisplay}` : ""}</option>)}
            </select>
          </div>
          <div className="space-y-1.5">
            <Label htmlFor="chatgpt-reg-email">{t("chatgptRegister.email")}</Label>
            <Input id="chatgpt-reg-email" value={email} onChange={(e) => setEmail(e.target.value)} placeholder={provider === "manual" ? "name@example.com" : t("chatgptRegister.emailPlaceholder")} />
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
            <Button onClick={() => void start()} disabled={busy || active}>
              {busy ? <Spinner /> : <UserPlus />}{t("chatgptRegister.start")}
            </Button>
          </div>
        </div>
      </section>

      {error ? <div className="rounded-lg border border-destructive/40 bg-destructive/5 p-3 text-sm text-destructive">{error}</div> : null}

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
          </div>
          {task.error ? <p className="rounded-md bg-destructive/10 p-2 text-sm text-destructive">{task.error}</p> : null}
          {task.state === "waiting_otp" && task.emailProvider === "manual" ? <div className="flex gap-2">
            <Input value={otp} onChange={(e) => setOtp(e.target.value)} placeholder={t("chatgptRegister.otpPlaceholder")} />
            <Button onClick={() => void submitOTP()} disabled={busy || !otp.trim()}>{t("chatgptRegister.submitOtp")}</Button>
          </div> : null}
          <div className="max-h-64 overflow-auto rounded-md bg-muted/40 p-3 font-mono text-xs leading-5">
            {task.logs.length ? task.logs.map((line, index) => <div key={`${index}-${line}`}>{line}</div>) : <span className="text-muted-foreground">{t("common.loading")}</span>}
          </div>
        </div>
      </section> : null}

      {recent.length > 1 ? <section className="rounded-lg border bg-card shadow-sm">
        <div className="p-6 pb-3"><div className="flex items-center gap-2 text-base font-semibold"><RefreshCw className="size-4" />{t("chatgptRegister.recentTitle")}</div></div>
        <div className="space-y-2 p-6 pt-0">
          {recent.slice(0, 20).map((item) => <button key={item.id} type="button" onClick={() => setTask(item)} className="flex w-full items-center justify-between gap-3 rounded-md border px-3 py-2 text-left text-sm hover:bg-muted/50">
            <span className="truncate">{item.email || item.id}</span>
            <span className="shrink-0 text-xs text-muted-foreground">{item.state} · {item.step}</span>
          </button>)}
        </div>
      </section> : null}
    </div>
  );
}
