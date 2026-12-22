import { canAct } from "./task-actions";
import { useTaskCommand } from "./use-task-command";
import { TaskPrompt } from "./task-prompt";
import { ProxyExit } from "./proxy-exit";
import { StartupProgress } from "./startup-progress";
import { UpstreamButton, VerificationNotice } from "./upstream-response";
import { CheckBindingButton } from "./binding-dialog";
import { resultLabelKey, stateLabel } from "./queries";
import { AlertCircle, CheckCircle2, Copy, RefreshCw, XCircle } from "lucide-react";
import { useTranslation } from "react-i18next";
import { Link } from "react-router-dom";
import { toast } from "sonner";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Spinner } from "@/components/ui/spinner";
import type { MuseBatchItemDTO, MuseBatchDTO, MuseRegistrationSessionDTO } from "@/features/muse-register/muse-register-api";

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
      <BatchTotals batch={batch} />
      <div className="space-y-2">
        {batch.items.map((item) => (
          <div key={`${item.index}-${item.email}`} className="flex min-w-0 flex-wrap items-center gap-2 rounded-lg border border-border/60 bg-secondary/15 px-3 py-2 text-xs">
            <span className="w-6 shrink-0 text-muted-foreground">#{item.index}</span>
            <span className="min-w-0 flex-1 truncate font-mono">{item.email}</span>
            <Badge variant="outline">{t(`museRegister.providers.${item.provider}`)}</Badge>
            <Badge variant={item.registrationResult === "success" ? "default" : item.registrationResult === "failed" || item.registrationResult === "blocked" || item.state === "failed" ? "destructive" : "secondary"}>
              {item.registrationResult ? t(resultLabelKey(item.registrationResult, item.result?.existing, item.verificationKind || item.upstream?.verification?.kind)) : stateLabel(item.state, t)}
            </Badge>
            {item.result?.accountId ? <span className="text-muted-foreground">#{item.result.accountId}</span> : null}
            {item.manualReason && !canAct(item, "submit_otp") && <span className="text-xs text-muted-foreground">{item.manualReason}</span>}
            {running && item.sessionId && !error && (
              <BatchPrompt key={item.sessionId} item={item} batchId={batch.id} disabled={cancelling} />
            )}
            {item.registrationResult === "checkpoint" || item.upstream?.verification ? (
              <div className="min-w-0 basis-full"><VerificationNotice diagnostic={item} result={item.registrationResult} /></div>
            ) : (
              <>
                {item.errorMessage && <span className="w-full break-words text-destructive sm:w-auto">{item.errorMessage}</span>}
                {(item.registrationResult || item.errorMessage) && <UpstreamButton diagnostic={item} />}
              </>
            )}
          </div>
        ))}
      </div>
    </section>
  );
}

function BatchTotals({ batch }: { batch: MuseBatchDTO }) {
  const { t } = useTranslation();
  const totals: [string, number | undefined][] = [
    ["outcomes.registered", batch.registered],
    ["outcomes.loggedIn", batch.loggedIn],
    ["outcomes.unclassified", batch.unclassified],
    ["records.status.waitlist", batch.waitlisted],
    ["records.status.checkpoint", batch.verificationRequired],
    ["records.status.blocked", batch.blocked],
    ["records.status.failed", batch.failed],
    ["records.status.cancelled", batch.cancelled],
  ];
  // A previous API version can only provide aggregate counts.
  if (batch.registered === undefined) totals.unshift(["records.status.success", batch.succeeded]);
  if (batch.waitlisted === undefined) totals.push(["outcomes.pending", batch.waitingAccess]);
  return (
    <div role="status" className="mb-3 space-y-2 text-xs tabular-nums">
      <div className="flex items-center gap-3">
        <span>{t("museRegister.batchProgress", { completed: batch.completed, total: batch.total })}</span>
        <div className="h-1.5 flex-1 overflow-hidden rounded-full bg-muted">
          <div className="h-full rounded-full bg-primary" style={{ width: `${100 * batch.completed / Math.max(1, batch.total)}%` }} />
        </div>
      </div>
      {batch.completed > 0 && (
        <dl className="flex flex-wrap gap-x-3 gap-y-1.5 leading-5">
          {totals.map(([key, count]) => count || (key === "outcomes.registered" && count === 0) ? (
            <div className="flex items-center gap-1" key={key}>
              <dt className="text-muted-foreground">{t("museRegister." + key)}</dt>
              <dd className="font-semibold">{count}</dd>
            </div>
          ) : null)}
        </dl>
      )}
    </div>
  );
}

function BatchPrompt({ item, batchId, disabled }: { item: MuseBatchItemDTO; batchId: string; disabled: boolean }) {
  const { t } = useTranslation();
  const command = useTaskCommand(item, { source: "batch", id: batchId });
  const decision = canAct(item, "approve_login") || canAct(item, "select_account");
  if (!decision && !canAct(item, "submit_otp") && !canAct(item, "cancel")) return null;
  return (
    <div className="basis-full space-y-2">
      {decision && <p className="text-xs text-muted-foreground" role="status">{t("museRegister.batchDecision")}</p>}
      <TaskPrompt session={item} command={command} disabled={disabled} />
    </div>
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

export function SessionDetails({ onOpenChild, bindingBusy, session, command, onRebind, onPrepareRegistration }: {
  onPrepareRegistration?: () => void;
  onOpenChild?: () => void;
  bindingBusy: boolean;
  session: MuseRegistrationSessionDTO;
  command: ReturnType<typeof useTaskCommand>;
  onRebind: (id: number) => void;
}) {
  const { t } = useTranslation();
  const { submitting } = command;
  const copy = (value: string) => {
    void navigator.clipboard?.writeText(value).then(() => toast.success(t("museRegister.copied"))).catch(() => undefined);
  };

  const result = session.result;
  const accessSession = session.kind === "register" || session.kind === "login";
  const notActivated = accessSession && session.registrationResult && session.registrationResult !== "success";
  const pendingAccountId = accessSession && session.state === "done" && session.accountId && notActivated ? session.accountId : undefined;
  const pendingKind = session.verificationKind || session.upstream?.verification?.kind ||
    (session.registrationResult === "age" || session.registrationResult === "face" ? session.registrationResult : undefined);
  const pendingType = pendingKind
    ? t("museRegister.verification." + pendingKind, { defaultValue: t("museRegister.verification.other") })
    : session.registrationResult === "waitlist"
      ? t("museRegister.records.status.waitlist")
      : t("museRegister.verification.other");
  const pendingTitle = pendingAccountId && session.registrationResult !== "waitlist"
    ? t("museRegister.existingCheckpoint", { type: pendingType }) : undefined;
  const pendingHelp = pendingAccountId
    ? session.registrationResult === "waitlist"
      ? t("museRegister.boundPending")
      : t("museRegister.existingCheckpointHelp", { type: pendingType })
    : t("museRegister.notSaved");
  const canRebindPending = !!pendingAccountId && session.registrationResult !== "blocked" &&
    session.registrationResult !== "failed" && session.registrationResult !== "cancelled";
  const rebindProbe = session.kind === "rebind" && session.startup?.proxyChecks?.at(-1);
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
      {session.kind !== "rebind" && session.startup && <StartupProgress timing={session.startup} />}
      {rebindProbe && rebindProbe.exitIp && <ProxyExit exitIp={rebindProbe.exitIp} country={rebindProbe.country} />}
      {session.kind === "rebind" && (session.state === "starting" || session.state === "sending_otp") && (
        <div role="status" className="flex items-start gap-2 rounded-lg border border-border/70 bg-secondary/20 p-3 text-sm">
          <Spinner className="mt-0.5 size-4 shrink-0" />
          <div>
            <p className="font-medium">{t(session.state === "starting" ? "museRegister.preparingRebind" : "museRegister.states.sending_otp")}</p>
            <p className="mt-1 text-xs leading-5 text-muted-foreground">{t("museRegister.backgroundRebind")}</p>
          </div>
        </div>
      )}
      {session.state === "reconciling" && (
        <p role="status" className="flex items-start gap-2 rounded-lg border bg-secondary/25 p-3 text-sm leading-6">
          <Spinner className="mt-1 size-4 shrink-0" />{t("museRegister.reconcilingHelp")}
        </p>
      )}
      <TaskPrompt session={session} command={command} />
      {onPrepareRegistration ? (
        <div className="space-y-2 rounded-lg border border-border bg-secondary/30 p-3 text-sm">
          <p role="status">{t(session.emailProvider === "manual" ? "museRegister.unregisteredManual" : "museRegister.unregisteredReleased")}</p>
          <Button type="button" size="sm" variant="outline" disabled={submitting} onClick={onPrepareRegistration}>
            {t("museRegister.prepareRegistration")}
          </Button>
          <UpstreamButton diagnostic={session} />
        </div>
      ) : session.upstream?.verification?.kind === "web" ? (
        <VerificationNotice diagnostic={session} note={session.bindingReview ? t("museRegister.bindingReviewHelp") : undefined} />
      ) : session.bindingReview ? (
        <div role="status" className="space-y-2 rounded-lg border border-amber-500/25 bg-amber-500/5 p-3 text-sm leading-6">
          <p>{t("museRegister.bindingReviewHelp")}</p>
          <UpstreamButton diagnostic={session} />
        </div>
      ) : session.registrationResult === "checkpoint" || (session.state === "done" && notActivated && !result?.accountId) ? (
        <div className="space-y-2">
          <VerificationNotice diagnostic={session} result={session.registrationResult}
            title={pendingTitle}
            note={session.state === "done" ? pendingHelp : undefined} />
          {canRebindPending && pendingAccountId && Number.isSafeInteger(pendingAccountId) ? (
            <div className="flex flex-wrap items-center gap-2">
              <Button size="sm" disabled={bindingBusy} onClick={() => onRebind(pendingAccountId)}>{t("museRegister.modeRebind")}</Button>
              <CheckBindingButton accountId={String(pendingAccountId)} nodeId={session.egressNodeId?.toString()} />
            </div>
          ) : null}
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
        <CheckBindingButton accountId={String(session.accountId)} nodeId={session.egressNodeId?.toString()} />
      ) : null}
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
            <UpstreamButton diagnostic={session} />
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
