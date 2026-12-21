import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { AlertCircle, CheckCircle2, Copy, RefreshCw, Send, UserPlus, XCircle } from "lucide-react";
import { useEffect, useMemo, useState } from "react";
import { useTranslation } from "react-i18next";
import { Link } from "react-router-dom";
import { toast } from "sonner";

import { ApiError } from "@/shared/api/client";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Spinner } from "@/components/ui/spinner";
import { Textarea } from "@/components/ui/textarea";
import { listAccounts } from "@/features/accounts/accounts-api";
import { listEgressNodes } from "@/features/settings/settings-api";
import {
  cancelMuseRegistration,
  getMuseRegistration,
  getMuseRegistrationOptions,
  resendMuseRegistrationOTP,
  startMuseRebind,
  startMuseRegistration,
  submitMuseRegistrationOTP,
  type MuseRegistrationSessionDTO,
} from "@/features/muse-register/muse-register-api";

function unavailable(error: unknown) {
  return error instanceof ApiError && [401, 403, 404, 410].includes(error.status);
}

// Do not queue sensitive submissions offline or replay them automatically.
const privateMutation = { gcTime: 0, retry: false, networkMode: "always" } as const;
const terminalStates = new Set(["done", "failed", "blocked", "cancelled"]);
const stateBadgeVariant: Record<string, "default" | "secondary" | "destructive" | "outline"> = {
  done: "default", failed: "destructive", blocked: "destructive", cancelled: "outline",
};

function stateLabel(state: string, t: (key: string) => string): string {
  const key = `museRegister.states.${state}`;
  const label = t(key);
  return label === key ? state : label;
}

export function MuseRegisterPage() {
  const { t } = useTranslation();
  const optionsQuery = useQuery({ queryKey: ["muse-registration-options"], queryFn: getMuseRegistrationOptions });
  const egressQuery = useQuery({ queryKey: ["egress-nodes", "muse"], queryFn: () => listEgressNodes({ scope: "muse", pageSize: 100 }) });
  const [mode, setMode] = useState<"register" | "rebind">("register");
  const museAccountsQuery = useQuery({ queryKey: ["accounts", "muse", "rebind"], queryFn: () => listAccounts({ page: 1, pageSize: 100, provider: "muse" }), enabled: mode === "rebind" });
  const [rebindAccountId, setRebindAccountId] = useState("");
  const [country, setCountry] = useState("SG");
  const [emailProvider, setEmailProvider] = useState("");
  const [email, setEmail] = useState("");
  const [mailbox, setMailbox] = useState("");
  const [inviteCodes, setInviteCodes] = useState("");
  const [firstName, setFirstName] = useState("");
  const [lastName, setLastName] = useState("");
  const [dateOfBirth, setDateOfBirth] = useState("");
  const [egressNodeId, setEgressNodeId] = useState("");
  const [sessionId, setSessionId] = useState<string | null>(null);
  const [startError, setStartError] = useState("");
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

  // Per-call success handlers run only while the page is still mounted.
  const showSession = (data: MuseRegistrationSessionDTO) => {
    queryClient.setQueryData(["muse-registration", data.sessionId], data);
    setSessionId(data.sessionId);
    setInviteCodes("");
    setFirstName("");
    setLastName("");
    setDateOfBirth("");
    setMailbox("");
  };
  const startOptions = {
    ...privateMutation,
    onMutate: () => {
      setSessionId(null);
      setStartError("");
    },
    onError: (error: Error) => {
      setStartError(error instanceof ApiError && ["museNewSessionStorage", "museRegistrationInvalid", "adminUnauthorized", "invalidRequest"].includes(error.code)
        ? error.message : t("apiErrors.museRegistrationFailed"));
    },
  };
  const startMutation = useMutation({ ...startOptions, mutationFn: startMuseRegistration });
  const rebindMutation = useMutation({ ...startOptions, mutationFn: startMuseRebind });
  const otpMutation = useMutation({
    ...privateMutation,
    mutationFn: (code: string) => submitMuseRegistrationOTP(sessionId as string, code),
    onSuccess: (data) => {
      cacheSession(data);
      if (data.state === "done") toast.success(t("museRegister.done"));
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

  const providers = optionsQuery.data?.emailProviders?.length ? optionsQuery.data.emailProviders : ["manual", "omnimail", "icloud"];
  const effectiveProvider = emailProvider || optionsQuery.data?.defaultEmailProvider || "manual";
  const egressNodes = useMemo(() => egressQuery.data?.items ?? [], [egressQuery.data]);
  const active = Boolean(sessionId) && !expired && !terminalStates.has(session?.state ?? "");
  const submitting = otpMutation.isPending || resendMutation.isPending || cancelMutation.isPending;
  const starting = startMutation.isPending || rebindMutation.isPending;
  const busy = starting || submitting || active;
  const museAccounts = useMemo(() => museAccountsQuery.data?.items ?? [], [museAccountsQuery.data]);

  const handleStart = () => {
    if (effectiveProvider === "manual" && email.trim() === "") {
      toast.error(t("museRegister.emailRequired"));
      return;
    }
    if (egressNodeId && !Number.isSafeInteger(Number(egressNodeId))) {
      toast.error(t("museRegister.invalidId"));
      return;
    }
    const codes = inviteCodes.split(/[\n,;]+/).map((item) => item.trim()).filter(Boolean);
    startMutation.mutate({
      email: email.trim(), emailProvider: effectiveProvider, mailbox: mailbox.trim(),
      inviteCodes: codes.length ? codes : undefined,
      firstName: firstName.trim() || undefined, lastName: lastName.trim() || undefined,
      dateOfBirth: dateOfBirth.trim() || undefined,
      egressNodeId: egressNodeId ? Number(egressNodeId) : undefined,
    }, { onSuccess: showSession, onSettled: startMutation.reset });
  };

  const handleStartRebind = () => {
    if (!rebindAccountId) { toast.error(t("museRegister.accountRequired")); return; }
    if (effectiveProvider === "manual" && email.trim() === "") { toast.error(t("museRegister.newEmailRequired")); return; }
    if (!Number.isSafeInteger(Number(rebindAccountId)) || (egressNodeId && !Number.isSafeInteger(Number(egressNodeId)))) {
      toast.error(t("museRegister.invalidId"));
      return;
    }
    rebindMutation.mutate({
      accountId: Number(rebindAccountId), newEmail: email.trim() || undefined,
      emailProvider: effectiveProvider, mailbox: mailbox.trim() || undefined,
      country: country.trim() || undefined, egressNodeId: egressNodeId ? Number(egressNodeId) : undefined,
    }, { onSuccess: showSession, onSettled: rebindMutation.reset });
  };

  const copy = (value: string) => {
    void navigator.clipboard?.writeText(value).then(() => toast.success(t("museRegister.copied"))).catch(() => undefined);
  };

  const result = session?.result;
  const statusError = sessionQuery.error instanceof ApiError && sessionQuery.error.status === 403
    ? t("apiErrors.museRegistrationForbidden")
    : sessionQuery.error instanceof ApiError && sessionQuery.error.status === 401
      ? t("apiErrors.adminUnauthorized")
      : expired ? t("museRegister.expired") : t("museRegister.readFailed");
  return (
    <div className="space-y-4">
      <div className="grid gap-4 xl:grid-cols-[minmax(0,1fr)_minmax(0,1.05fr)]">
        <section className="min-w-0 rounded-xl border border-border/70 bg-card p-4">
          <div className="mb-3 flex flex-wrap items-center gap-2">
            <UserPlus className="h-4 w-4 text-primary" />
            <h2 className="text-sm font-medium">{mode === "rebind" ? t("museRegister.rebindTitle") : t("museRegister.formTitle")}</h2>
            <div className="ml-auto flex gap-1 rounded-full border border-border/70 p-0.5">
              <Button size="sm" variant={mode === "register" ? "default" : "ghost"} disabled={busy} onClick={() => setMode("register")}>{t("museRegister.modeRegister")}</Button>
              <Button size="sm" variant={mode === "rebind" ? "default" : "ghost"} disabled={busy} onClick={() => setMode("rebind")}>{t("museRegister.modeRebind")}</Button>
            </div>
          </div>
          <fieldset disabled={busy} className="grid min-w-0 gap-3 sm:grid-cols-2">
            {mode === "rebind" ? (
              <>
                <div className="space-y-1.5 sm:col-span-2">
                  <Label htmlFor="muse-rebind-account">{t("museRegister.rebindAccount")}</Label>
                  <Select value={rebindAccountId} onValueChange={setRebindAccountId}>
                    <SelectTrigger id="muse-rebind-account"><SelectValue placeholder={t("museRegister.rebindAccountPlaceholder")} /></SelectTrigger>
                    <SelectContent>
                      {museAccounts.map((account) => (
                        <SelectItem key={account.id} value={account.id}>{account.email || account.name} · {account.id}</SelectItem>
                      ))}
                    </SelectContent>
                  </Select>
                </div>
                <div className="space-y-1.5">
                  <Label htmlFor="muse-rebind-country">{t("museRegister.country")}</Label>
                  <Input id="muse-rebind-country" value={country} onChange={(event) => setCountry(event.target.value)} placeholder="SG" />
                </div>
              </>
            ) : null}
            <div className="space-y-1.5">
              <Label htmlFor="muse-reg-provider">{t("museRegister.emailProvider")}</Label>
              <Select value={effectiveProvider} onValueChange={setEmailProvider}>
                <SelectTrigger id="muse-reg-provider"><SelectValue /></SelectTrigger>
                <SelectContent>
                  {providers.map((value) => (
                    <SelectItem key={value} value={value}>{t(`museRegister.providers.${value}`)}</SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="muse-reg-email">{mode === "rebind" ? t("museRegister.newEmail") : t("museRegister.email")}</Label>
              <Input id="muse-reg-email" value={email} onChange={(event) => setEmail(event.target.value)} placeholder={effectiveProvider === "manual" ? "name@example.com" : t("museRegister.emailAutoPlaceholder")} />
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="muse-reg-mailbox">{t("museRegister.mailbox")}</Label>
              <Input id="muse-reg-mailbox" value={mailbox} onChange={(event) => setMailbox(event.target.value)} placeholder={t("museRegister.mailboxPlaceholder")} />
            </div>
            <div className="space-y-1.5">
              <Label htmlFor="muse-reg-egress">{t("museRegister.egressNode")}</Label>
              <Select value={egressNodeId || "auto"} onValueChange={(value) => setEgressNodeId(value === "auto" ? "" : value)}>
                <SelectTrigger id="muse-reg-egress"><SelectValue /></SelectTrigger>
                <SelectContent>
                  <SelectItem value="auto">{t("museRegister.egressAuto")}</SelectItem>
                  {egressNodes.map((node) => (
                    <SelectItem key={node.id} value={node.id}>{node.name}{node.exitIp ? ` · ${node.exitIp}` : ""}</SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </div>
            {mode === "register" ? (
              <>
                <div className="space-y-1.5 sm:col-span-2">
                  <Label htmlFor="muse-reg-invites">{t("museRegister.inviteCodes")}</Label>
                  <Textarea id="muse-reg-invites" rows={2} value={inviteCodes} onChange={(event) => setInviteCodes(event.target.value)} placeholder={"0NOSWJ\nABC123"} />
                  <p className="text-[11px] text-muted-foreground">{t("museRegister.inviteCodesHelp")}</p>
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
          </fieldset>
          <div className="mt-4 flex flex-wrap items-center gap-2">
            <Button onClick={mode === "rebind" ? handleStartRebind : handleStart} disabled={busy}>
              {starting ? <Spinner /> : <Send />}
              {mode === "rebind" ? t("museRegister.startRebind") : t("museRegister.start")}
            </Button>
            {active && session ? (
              <Button variant="outline" onClick={() => cancelMutation.mutate(undefined, { onSettled: cancelMutation.reset })} disabled={submitting || session.state === "confirming"}>
                <XCircle />{t("museRegister.cancel")}
              </Button>
            ) : null}
          </div>
        </section>

        <section className="min-w-0 rounded-xl border border-border/70 bg-card p-4">
          <div className="mb-3 flex flex-wrap items-center gap-2">
            <RefreshCw className="h-4 w-4 text-primary" />
            <h2 className="text-sm font-medium">{t("museRegister.sessionTitle")}</h2>
            {session ? <Badge variant={stateBadgeVariant[session.state] ?? "secondary"}>{stateLabel(session.state, t)}</Badge> : null}
            {sessionQuery.isFetching && sessionId ? <Spinner className="ml-auto" /> : null}
          </div>
          {startError || sessionQuery.isError ? (
            <div role="alert" className="flex items-start gap-2 rounded-lg border border-destructive/30 bg-destructive/5 p-3 text-sm text-destructive">
              <AlertCircle className="mt-0.5 size-4 shrink-0" />
              <div className="min-w-0 space-y-2">
                <p className="break-words leading-5">{startError || statusError}</p>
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
            <div className="space-y-3">
              <div className="grid gap-2 text-xs sm:grid-cols-2">
                <InfoRow label={t("museRegister.sessionId")} value={session.sessionId} mono />
                <InfoRow label={t("museRegister.emailProvider")} value={t(`museRegister.providers.${session.emailProvider || "manual"}`)} />
                <InfoRow label={t("museRegister.email")} value={session.email || "-"} />
                {session.mailbox ? <InfoRow label={t("museRegister.mailbox")} value={session.mailbox} /> : null}
                <InfoRow label={t("museRegister.expiresAt")} value={new Date(session.expiresAt).toLocaleString()} />
              </div>
              {(session.state === "awaiting_otp" || session.state === "auto_waiting") ? (
                <div className="rounded-lg border border-border/70 bg-secondary/25 p-3">
                  {session.state === "auto_waiting" ? (
                    <p className="flex items-center gap-2 text-xs text-muted-foreground"><Spinner />{t("museRegister.autoWaiting")}</p>
                  ) : (
                    <CodeInput
                      key={session.sessionId}
                      busy={submitting}
                      pending={otpMutation.isPending}
                      onSubmit={(code) => otpMutation.mutate(code, { onSettled: otpMutation.reset })}
                      onResend={session.kind === "rebind" ? undefined : () => resendMutation.mutate(undefined, { onSettled: resendMutation.reset })}
                    />
                  )}
                </div>
              ) : null}
              {session.errorMessage ? (
                <div className="flex items-start gap-2 rounded-lg border border-destructive/30 bg-destructive/5 p-3 text-xs text-destructive">
                  <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" />
                  <p className="break-words text-sm">{session.errorMessage}</p>
                </div>
              ) : null}
              {session.state === "done" && result ? (
                <div className="space-y-2 rounded-lg border border-primary/30 bg-primary/5 p-3 text-xs">
                  <p className="flex items-center gap-2 font-medium text-primary"><CheckCircle2 className="h-4 w-4" />{t("museRegister.resultTitle")}</p>
                  {result.oldEmail ? <InfoRow label={t("museRegister.oldEmail")} value={result.oldEmail} /> : null}
                  {result.newEmail ? <InfoRow label={t("museRegister.newEmail")} value={result.newEmail} /> : null}
                  {result.boundEmail ? <InfoRow label={t("museRegister.boundEmail")} value={result.boundEmail} mono /> : <InfoRow label={t("museRegister.email")} value={result.email} />}
                  {result.frlAccountId ? <InfoRow label="Account ID" value={result.frlAccountId} mono /> : null}
                  {result.vmId ? <InfoRow label="VM ID" value={result.vmId} mono /> : null}
                  {result.accountId ? <InfoRow label={t("museRegister.savedAccountId")} value={String(result.accountId)} mono /> : null}
                  {result.inviteCode ? <InfoRow label={t("museRegister.redeemedCode")} value={result.inviteCode} mono /> : null}
                  {result.ownInviteCode ? (
                    <div className="flex items-center gap-2">
                      <span className="text-muted-foreground">{t("museRegister.ownInviteCode")}</span>
                      <code className="rounded bg-secondary/70 px-1.5 py-0.5 font-mono">{result.ownInviteCode}</code>
                      <span className="text-muted-foreground">{t("museRegister.ownInviteQuota", { used: result.ownInviteUseCount ?? 0, max: result.ownInviteMaxUses ?? 0, remaining: result.ownInviteRemaining ?? 0 })}</span>
                      <Button variant="ghost" size="sm" onClick={() => copy(result.ownInviteCode as string)}><Copy />{t("museRegister.copy")}</Button>
                    </div>
                  ) : null}
                  <div className="pt-1"><Button asChild variant="outline" size="sm"><Link to="/accounts">{t("museRegister.viewAccounts")}</Link></Button></div>
                </div>
              ) : null}
              <div>
                <p className="mb-1.5 text-xs text-muted-foreground">{t("museRegister.logs")}</p>
                <pre className="max-h-72 overflow-auto whitespace-pre-wrap break-words rounded-lg border border-border/70 bg-secondary/25 p-3 font-mono text-[11px] leading-5">{session.logs?.length ? session.logs.join("\n") : t("museRegister.noLogs")}</pre>
              </div>
            </div>
          )}
        </section>
      </div>
    </div>
  );
}

// Scope the code to the visible prompt. Expiry, cancellation and a session
// change all unmount the input, including any unsubmitted digits.
function CodeInput({ busy, pending, onSubmit, onResend }: {
  busy: boolean;
  pending: boolean;
  onSubmit: (code: string) => void;
  onResend?: () => void;
}) {
  const { t } = useTranslation();
  const [otp, setOtp] = useState("");
  return (
    <form onSubmit={(event) => {
      event.preventDefault();
      if (!busy && otp) {
        onSubmit(otp);
        setOtp("");
      }
    }}>
      <Label htmlFor="muse-reg-otp" className="mb-1.5 block text-xs">{t("museRegister.otpLabel")}</Label>
      <div className="flex flex-wrap gap-2">
        <Input className="min-w-24 flex-1" id="muse-reg-otp" value={otp} disabled={busy} autoComplete="off" onChange={(event) => setOtp(event.target.value.replace(/[^0-9]/g, "").slice(0, 8))} placeholder={t("museRegister.otpPlaceholder")} />
        <Button type="submit" disabled={busy || !otp}>{pending ? <Spinner /> : <CheckCircle2 />}{t("museRegister.submitOtp")}</Button>
        {onResend ? <Button type="button" variant="outline" onClick={() => { setOtp(""); onResend(); }} disabled={busy}>{t("museRegister.resend")}</Button> : null}
      </div>
    </form>
  );
}

function InfoRow({ label, value, mono }: { label: string; value: string; mono?: boolean }) {
  return (
    <div className="flex min-w-0 items-baseline gap-2">
      <span className="shrink-0 text-muted-foreground">{label}</span>
      <span className={mono ? "min-w-0 break-all font-mono" : "min-w-0 break-all"}>{value}</span>
    </div>
  );
}
