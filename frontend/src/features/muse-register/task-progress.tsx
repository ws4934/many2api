import { canAct } from "./task-actions";
import { useMutation } from "@tanstack/react-query";
import { MetaAccountChoice } from "./meta-account-choice";
import { StartupProgress } from "./startup-progress";
import { UpstreamButton } from "./upstream-response";
import { CheckBindingButton } from "./binding-dialog";
import { privateMutation, stateLabel } from "./queries";
import { AlertCircle, CheckCircle2, Copy, RefreshCw, XCircle } from "lucide-react";
import { useId, useState } from "react";
import { useTranslation } from "react-i18next";
import { Link } from "react-router-dom";
import { toast } from "sonner";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Spinner } from "@/components/ui/spinner";
import { cancelMuseRegistration, continueMuseRegistrationLogin, selectMuseAccount, submitMuseRegistrationOTP, type MuseBatchItemDTO, type MuseBatchDTO, type MuseRegistrationSessionDTO } from "@/features/muse-register/muse-register-api";

export function BatchPanel({ batch, error, fetching, cancelling, onCancel, onRefresh }: {
  batch: MuseBatchDTO | null; error: string; fetching: boolean; cancelling: boolean; onRefresh?: () => void; onCancel: () => void;
}) {
  const { t } = useTranslation();
  const warning = error && (
    <div role="alert" className="flex flex-wrap items-center gap-2 text-sm text-destructive">
      <AlertCircle className="size-4" /><span>{error}</span>
      {onRefresh && <Button variant="outline" size="sm" disabled={fetching} onClick={onRefresh}>
        <RefreshCw />{t("museRegister.refreshStatus")}
      </Button>}
      {!batch && onRefresh && <Button variant="outline" size="sm" onClick={onCancel} disabled={cancelling}>{t("museRegister.cancel")}</Button>}
    </div>
  );
  if (!batch) return (
    <section className="min-w-0 rounded-xl border border-border/70 bg-card p-4">
      <h2 className="mb-3 flex items-center gap-2 text-sm font-medium"><RefreshCw className="size-4" />{t("museRegister.batchStatus")}</h2>
      {warning || <p className="py-10 text-center text-sm text-muted-foreground">{t(fetching ? "common.loading" : "museRegister.empty")}</p>}
    </section>
  );
  const running = batch.state === "running";
  return (
    <section className="min-w-0 rounded-xl border border-border/70 bg-card p-4">
      {warning}
      <div className="mb-3 flex flex-wrap items-center gap-2">
        <RefreshCw className="h-4 w-4 text-primary" />
        <h2 className="text-sm font-medium">{t("museRegister.batchStatus")}</h2>
        <Badge variant={batch.state === "failed" ? "destructive" : batch.state === "done" ? "default" : batch.state === "cancelled" ? "outline" : "secondary"}>{stateLabel(batch.state, t)}</Badge>
        {fetching && running ? <Spinner className="ml-auto" /> : null}
        {running ? <Button variant="outline" size="sm" className="ml-auto" onClick={onCancel} disabled={cancelling}><XCircle />{t("museRegister.cancelBatch")}</Button> : null}
      </div>
      <p className="mb-3 text-xs leading-5 text-muted-foreground">{t("museRegister.batchProgress", {
        completed: batch.completed, total: batch.total, succeeded: batch.succeeded, failed: batch.failed,
        waiting: batch.waitingAccess ?? 0, cancelled: batch.cancelled ?? 0,
      })}</p>
      <div className="space-y-2">
        {batch.items.map((item) => (
          <div key={`${item.index}-${item.email}`} className="flex min-w-0 flex-wrap items-center gap-2 rounded-lg border border-border/60 bg-secondary/15 px-3 py-2 text-xs">
            <span className="w-6 shrink-0 text-muted-foreground">#{item.index}</span>
            <span className="min-w-0 flex-1 truncate font-mono">{item.email}</span>
            <Badge variant="outline">{t(`museRegister.providers.${item.provider}`)}</Badge>
            <Badge variant={item.registrationResult === "success" ? "default" : item.registrationResult === "failed" || item.state === "failed" ? "destructive" : "secondary"}>
              {item.registrationResult ? t(`museRegister.records.status.${item.registrationResult}`) : stateLabel(item.state, t)}
            </Badge>
            {item.result?.accountId ? <span className="text-muted-foreground">#{item.result.accountId}</span> : null}
            {item.manualReason && <span className="text-xs text-muted-foreground">{item.manualReason}</span>}
            {running && item.state === "awaiting_otp" && item.sessionId && item.actions?.includes("submit_otp") && (
              <BatchManualCode key={item.sessionId} sessionId={item.sessionId} disabled={cancelling} onRefresh={onRefresh} />
            )}
            {running && item.sessionId && (item.actions?.includes("approve_login") || item.actions?.includes("select_account")) && (
              <BatchDecision key={item.sessionId + item.state} item={item} sessionId={item.sessionId} disabled={cancelling} onRefresh={onRefresh} />
            )}
            {item.errorMessage ? <><span className="w-full break-words text-destructive sm:w-auto">{item.errorMessage}</span><UpstreamButton diagnostic={item} /></> : null}
          </div>
        ))}
      </div>
    </section>
  );
}

function LoginDecision({ submitting, onLogin, onCancel, batch }: {
  submitting: boolean; onLogin: () => void; onCancel: () => void; batch?: boolean;
}) {
  const { t } = useTranslation();
  return (
    <div className="space-y-2 rounded-lg border border-primary/25 bg-primary/5 p-3 text-sm">
      <p role="status" className="font-medium">{t("museRegister.existingPrompt")}</p>
      <p className="leading-6 text-muted-foreground">{t("museRegister.existingHelp")}</p>
      <div className="flex flex-wrap gap-2 pt-1">
        <Button size="sm" disabled={submitting} onClick={onLogin}>{submitting && <Spinner />}{t("museRegister.continueLogin")}</Button>
        <Button size="sm" variant="outline" disabled={submitting} onClick={onCancel}>{t(batch ? "museRegister.skipItem" : "common.cancel")}</Button>
      </div>
    </div>
  );
}

function BatchDecision({ item, sessionId, disabled, onRefresh }: {
  item: MuseBatchItemDTO; sessionId: string; disabled: boolean; onRefresh?: () => void;
}) {
  const { t } = useTranslation();
  const choice = useMutation({
    ...privateMutation,
    mutationFn: (action: "login" | "skip" | { account: string }) => {
      if (action === "skip") return cancelMuseRegistration(sessionId);
      if (action === "login") return continueMuseRegistrationLogin(sessionId);
      return selectMuseAccount(sessionId, false, action.account);
    },
    onError: (err: Error) => toast.error(err.message),
    onSettled: () => onRefresh?.(),
  });
  const busy = disabled || choice.isPending || choice.isSuccess;
  const skip = () => choice.mutate("skip");
  return (
    <div className="basis-full space-y-2">
      <p className="text-xs text-muted-foreground" role="status">{t("museRegister.batchDecision")}</p>
      {item.actions?.includes("select_account") ? (
        <MetaAccountChoice session={item} cancelLabel={t("museRegister.skipItem")} busy={busy} onSelect={(account) => choice.mutate({ account })} onCancel={skip} />
      ) : (
        <LoginDecision batch submitting={busy} onLogin={() => choice.mutate("login")} onCancel={skip} />
      )}
    </div>
  );
}

function BatchManualCode({ sessionId, disabled, onRefresh }: { sessionId: string; disabled: boolean; onRefresh?: () => void }) {
  const { t } = useTranslation();
  const [submitted, setSubmitted] = useState(false);
  const submit = useMutation({
    ...privateMutation,
    mutationFn: (code: string) => submitMuseRegistrationOTP(sessionId, code),
    onSuccess: () => setSubmitted(true),
    onError: (err: Error) => toast.error(err.message),
    onSettled: () => onRefresh?.(),
  });
  return (
    <div className="basis-full space-y-2 rounded-lg bg-background p-3">
      <p role="status" className="text-xs text-muted-foreground">{t(submitted ? "museRegister.states.confirming" : "museRegister.manualFallback")}</p>
      {!submitted && <CodeInput busy={disabled || submit.isPending} pending={submit.isPending}
        onSubmit={(code) => submit.mutate(code, { onSettled: submit.reset })} />}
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
  const inputId = useId();
  return (
    <form onSubmit={(event) => {
      event.preventDefault();
      if (!busy && otp) {
        onSubmit(otp);
        setOtp("");
      }
    }}>
      <Label htmlFor={inputId} className="mb-1.5 block text-xs">{t("museRegister.otpLabel")}</Label>
      <div className="flex flex-wrap gap-2">
        <Input className="min-w-24 flex-1" id={inputId} value={otp} disabled={busy} autoComplete="off" onChange={(event) => setOtp(event.target.value.replace(/[^0-9]/g, "").slice(0, 8))} placeholder={t("museRegister.otpPlaceholder")} />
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

export function SessionDetails({ onOpenChild, bindingBusy, session, submitting, pending, onLogin, onSelectAccount, onCancel, onRebind, onSubmit, onResend, onPrepareRegistration }: {
  onPrepareRegistration?: () => void;
  onOpenChild?: () => void; bindingBusy: boolean;
  session: MuseRegistrationSessionDTO; submitting: boolean; pending: boolean;
  onSelectAccount: (id: string) => void;
  onLogin: () => void; onCancel: () => void; onRebind: (id: number) => void;
  onSubmit: (code: string) => void; onResend: () => void;
}) {
  const { t } = useTranslation();
  const copy = (value: string) => {
    void navigator.clipboard?.writeText(value).then(() => toast.success(t("museRegister.copied"))).catch(() => undefined);
  };

  const result = session.result;
  const accessSession = session.kind === "register" || session.kind === "login";
  const notActivated = accessSession && session.registrationResult && session.registrationResult !== "success";
  const rebindId = accessSession && !notActivated && !session.nextSessionId ? result?.accountId : undefined;
  const route = session.mailRoute;
  const channel = route?.delivery === "omnimail" ? (route.source === "icloud" ? "icloud" : "omnimail") : route?.delivery || session.emailProvider || "manual";
  return (
    <div className="space-y-3">
      <div className="grid gap-2 text-xs sm:grid-cols-2">
        <InfoRow label={t("museRegister.sessionId")} value={session.sessionId} mono />
        {session.emailProvider && <InfoRow label={t(session.kind === "login" ? "museRegister.loginChannel" : session.kind === "rebind" ? "museRegister.rebindMethod" : "museRegister.registrationPool")} value={t(`museRegister.providers.${channel}`)} />}
        <InfoRow label={t("museRegister.email")} value={session.email || "-"} />
        {session.accountId && !result && <InfoRow label={t("museRegister.savedAccountId")} value={String(session.accountId)} mono />}
        {session.mailbox && session.mailbox !== session.email ? <InfoRow label={t("museRegister.forwardTarget")} value={session.mailbox} /> : null}
        <InfoRow label={t("museRegister.expiresAt")} value={new Date(session.expiresAt).toLocaleString()} />
      </div>
      {session.startup && <StartupProgress timing={session.startup} />}
      {session.kind === "rebind" && (session.state === "starting" || session.state === "sending_otp") && (
        <div role="status" className="flex items-start gap-2 rounded-lg border border-border/70 bg-secondary/20 p-3 text-sm">
          <Spinner className="mt-0.5 size-4 shrink-0" />
          <div>
            <p className="font-medium">{t(session.state === "starting" ? "museRegister.preparingRebind" : "museRegister.states.sending_otp")}</p>
            <p className="mt-1 text-xs leading-5 text-muted-foreground">{t("museRegister.backgroundRebind")}</p>
          </div>
        </div>
      )}
      {canAct(session, "select_account") && (
        <MetaAccountChoice session={session} busy={submitting} onSelect={onSelectAccount} onCancel={onCancel} />
      )}
      {canAct(session, "approve_login") && (
        <LoginDecision submitting={submitting} onLogin={onLogin} onCancel={onCancel} />
      )}
      {canAct(session, "submit_otp") ? (
        <div className="rounded-lg border border-border/70 bg-secondary/25 p-3">
          {session.manualFallback && <p role="status" className="mb-2 text-xs text-muted-foreground">{session.manualReason && session.manualReason + " · "}{t("museRegister.manualFallback")}</p>}
          {session.state === "auto_waiting" ? (
            <>
              <p className="flex items-center gap-2 text-xs text-muted-foreground"><Spinner />{t("museRegister.autoWaiting")}</p>
              <details key={session.sessionId} className="mt-2 text-xs">
                <summary className="mb-2 cursor-pointer">{t("museRegister.providers.manual")}</summary>
                <CodeInput busy={submitting} pending={pending} onSubmit={onSubmit} />
              </details>
            </>
          ) : (
            <CodeInput
              key={session.sessionId}
              busy={submitting}
              pending={pending}
              onSubmit={onSubmit}
              onResend={canAct(session, "resend") ? onResend : undefined}
            />
          )}
        </div>
      ) : null}
      {onPrepareRegistration ? (
        <div className="space-y-2 rounded-lg border border-border bg-secondary/30 p-3 text-sm">
          <p role="status">{t(session.emailProvider === "manual" ? "museRegister.unregisteredManual" : "museRegister.unregisteredReleased")}</p>
          <Button type="button" size="sm" variant="outline" disabled={submitting} onClick={onPrepareRegistration}>
            {t("museRegister.prepareRegistration")}
          </Button>
        </div>
      ) : session.bindingReview ? (
        <div role="status" className="space-y-2 rounded-lg border border-amber-500/25 bg-amber-500/5 p-3 text-sm leading-6">
          <p>{t("museRegister.bindingReviewHelp")}</p>
          <UpstreamButton diagnostic={session} />
        </div>
      ) : session.errorMessage ? (
        <div className="flex items-start gap-2 rounded-lg border border-destructive/30 bg-destructive/5 p-3 text-xs text-destructive">
          <AlertCircle className="mt-0.5 h-4 w-4 shrink-0" />
          <div className="min-w-0 space-y-2">
            <p className="break-words text-sm">{session.kind === "login" && session.errorCode === "account_not_found" ? t("museRegister.domainNotFound") : session.errorMessage}</p>
            <UpstreamButton diagnostic={session} />
          </div>
        </div>
      ) : null}
      {session.accountId && Number.isSafeInteger(session.accountId) && ["failed", "cancelled", "blocked"].includes(session.state) ? (
        <CheckBindingButton accountId={String(session.accountId)} />
      ) : null}
      {session.state === "done" && notActivated && !result?.accountId && (
        <p role="status" className="rounded-lg border border-amber-500/25 bg-amber-500/5 p-3 text-sm leading-6">
          {t(session.accountId ? "museRegister.boundPending" : "museRegister.notSaved")}
        </p>
      )}
      {session.state === "done" && result && (!notActivated || result.accountId) ? (
        <div className="space-y-2 rounded-lg border border-primary/30 bg-primary/5 p-3 text-xs">
          <p className="flex items-center gap-2 font-medium text-primary">
            {notActivated ? <><AlertCircle className="h-4 w-4 text-amber-500" />{t("museRegister.records.step.saved_pending")}</> :
              <><CheckCircle2 className="h-4 w-4" />{t(session.kind === "rebind" ? "museRegister.rebindDone" : result.existing ? "museRegister.loginSaved" : "museRegister.resultTitle")}</>}
          </p>
          {accessSession && result.existing && result.accountCreated === false && (
            <p className="text-muted-foreground">{t("museRegister.boundRefreshed")}</p>
          )}
          {result.keptOldEmail && <p className="text-muted-foreground">{t("museRegister.records.step.retained")}</p>}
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
          <div className="flex flex-wrap gap-2 pt-1">
            {onOpenChild && <Button size="sm" onClick={onOpenChild}>{t("museRegister.openRebind")}</Button>}
            {rebindId && Number.isSafeInteger(rebindId) && (
              <Button size="sm" disabled={bindingBusy} onClick={() => onRebind(rebindId)}>{t("museRegister.modeRebind")}</Button>
            )}
            {rebindId && <CheckBindingButton accountId={String(rebindId)} />}
            <Button asChild variant="outline" size="sm"><Link to="/accounts?provider=muse">{t("museRegister.viewAccounts")}</Link></Button>
          </div>
        </div>
      ) : null}
      <div>
        <p className="mb-1.5 text-xs text-muted-foreground">{t("museRegister.logs")}</p>
        <pre className="max-h-72 overflow-auto whitespace-pre-wrap break-words rounded-lg border border-border/70 bg-secondary/25 p-3 font-mono text-[11px] leading-5">{session.logs?.length ? session.logs.join("\n") : t("museRegister.noLogs")}</pre>
      </div>
    </div>
  );
}
