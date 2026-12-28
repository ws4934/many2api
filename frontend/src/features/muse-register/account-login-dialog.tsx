import { canAct } from "./task-actions";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { LogIn, MailCheck, XCircle } from "lucide-react";
import { useState } from "react";
import { useTranslation } from "react-i18next";
import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Spinner } from "@/components/ui/spinner";
import { Switch } from "@/components/ui/switch";
import { TaskPrompt } from "./task-prompt";
import { useTaskCommand } from "./use-task-command";
import { cacheSession, useTaskSession } from "./use-task-tracking";
import { StartupProgress } from "./startup-progress";
import { UpstreamButton, VerificationNotice } from "./upstream-response";
import { privateMutation, resultLabelKey, stateLabel } from "./queries";
import { museFailure, startMuseLogin } from "./muse-register-api";

export function MuseLoginDialog({ accountId, label, email, onClose, onCheck, onRebind, nodeId }: {
  nodeId?: string;
  accountId: string;
  label: string;
  /** Saved address; empty when known to be missing, omitted when unknown. */
  email?: string;
  onClose: () => void;
  onCheck?: () => void;
  onRebind?: () => void;
}) {
  const { t } = useTranslation();
  const queryClient = useQueryClient();
  const [mode, setMode] = useState<"auto" | "manual" | "saved">("auto");
  const [askEmail, setAskEmail] = useState(email !== undefined && !email.trim());
  const [address, setAddress] = useState(askEmail && label.includes("@") ? label.trim() : "");
  const [retryProxySid, setRetryProxySid] = useState(true);
  const [sessionId, setSessionId] = useState<string | null>(null);
  const { query: sessionQuery, session, active, expired } = useTaskSession("login", sessionId);
  const command = useTaskCommand(session, { source: "dialog", accountId });
  const done = session?.state === "done";
  const pendingAccess = (done || session?.registrationResult === "checkpoint") && session.registrationResult && session.registrationResult !== "success";
  const pendingKind = session?.verificationKind || session?.upstream?.verification?.kind ||
    (session?.registrationResult === "age" || session?.registrationResult === "face" ? session.registrationResult : undefined);
  const pendingType = pendingKind
    ? t("museRegister.verification." + pendingKind, { defaultValue: t("museRegister.verification.other") })
    : session?.registrationResult === "waitlist"
      ? t("museRegister.records.status.waitlist")
      : t("museRegister.verification.other");
  const pendingTitle = done && session?.accountId && session.registrationResult !== "waitlist"
    ? t("museRegister.existingCheckpoint", { type: pendingType }) : undefined;
  const pendingHelp = done
    ? session?.accountId
      ? session.registrationResult === "waitlist"
        ? t("museRegister.boundPending")
        : t("museRegister.existingCheckpointHelp", { type: pendingType })
      : t("museRegister.boundPending")
    : undefined;
  const canRebindPending = !!session?.accountId && done && pendingAccess &&
    !["blocked", "failed", "cancelled"].includes(session.registrationResult || "");
  const startMutation = useMutation({
    ...privateMutation,
    onMutate: () => setSessionId(null),
    mutationFn: () => startMuseLogin({
      accountId: Number(accountId), email: askEmail ? address.trim() : undefined, emailProvider: mode === "saved" ? "manual" : mode,
      savedAccount: mode === "saved" || undefined, egressNodeId: nodeId ? Number(nodeId) : undefined,
      retryProxySid: retryProxySid || undefined,
    }),
    onSuccess: (data) => {
      setSessionId(data.sessionId);
      cacheSession(queryClient, data, true);
      if (!data.startup) toast.success(t("accounts.muse.reloginStarted"));
    },
    onError: (error: Error) => {
      const failure = museFailure(error);
      if (failure?.errorCode === "login_no_email") setAskEmail(true);
      if (!failure) toast.error(error.message);
    },
  });
  const busy = startMutation.isPending || command.submitting;
  const startFailure = startMutation.isError ? museFailure(startMutation.error) : undefined;

  return (
    <Dialog open onOpenChange={(open) => { if (!open) onClose(); }}>
      <DialogContent className="max-h-[90dvh] overflow-y-auto sm:max-w-lg">
        <DialogHeader>
          <DialogTitle>{t("accounts.muse.reloginTitle")}</DialogTitle>
          <DialogDescription>{t("accounts.muse.reloginDescription", { email: label })}</DialogDescription>
        </DialogHeader>
        <div className="space-y-3">
          {askEmail && <div className="space-y-1.5">
            <Label htmlFor="muse-login-email">{t("accounts.muse.loginEmail")}</Label>
            <Input id="muse-login-email" type="email" autoComplete="off" spellCheck={false} value={address}
              onChange={(event) => setAddress(event.target.value)} disabled={active || busy || done} />
            <p className="text-xs text-muted-foreground">{t("accounts.muse.loginEmailHelp")}</p>
          </div>}
          <div className="space-y-1.5">
            <Label htmlFor="muse-login-mode">{t("accounts.muse.otpMode")}</Label>
            <Select value={mode} onValueChange={(value) => setMode(value as typeof mode)} disabled={active || busy}>
              <SelectTrigger id="muse-login-mode"><SelectValue /></SelectTrigger>
              <SelectContent>
                <SelectItem value="auto">{t("accounts.muse.otpAuto")}</SelectItem>
                <SelectItem value="manual">{t("accounts.muse.otpManual")}</SelectItem>
                <SelectItem value="saved">{t("accounts.muse.savedLogin")}</SelectItem>
              </SelectContent>
            </Select>
            {mode !== "manual" && <p className="text-xs text-muted-foreground">{t(mode === "saved" ? "accounts.muse.savedLoginHelp" : "accounts.muse.otpAutoHelp")}</p>}
          </div>
          <div className="flex items-start gap-2 rounded-md bg-secondary/30 px-2.5 py-2 text-xs">
            <Switch id="muse-login-dialog-retry-sid" checked={retryProxySid} onCheckedChange={setRetryProxySid} className="mt-0.5" />
            <div className="min-w-0">
              <Label htmlFor="muse-login-dialog-retry-sid" className="text-xs">{t("museRegister.retryLoginSid")}</Label>
              <p className="mt-0.5 text-[11px] leading-4 text-muted-foreground">{t("museRegister.loginSidHint")}</p>
            </div>
          </div>
          {startMutation.isError && startFailure ? (
            <div role="alert" className="space-y-2 rounded-lg border border-destructive/25 bg-destructive/5 p-3 text-sm text-destructive">
              <p>{startMutation.error.message}</p>
              <VerificationNotice diagnostic={startFailure} />
            </div>
          ) : sessionQuery.isError ? (
            <div role="alert" className="space-y-2 text-sm text-destructive">
              <p>{t(expired ? "museRegister.expired" : "museRegister.readFailed")}</p>
              {!expired && <Button variant="outline" disabled={sessionQuery.isFetching} onClick={() => void sessionQuery.refetch()}>{t("museRegister.refreshStatus")}</Button>}
            </div>
          ) : session ? (
            <div className="space-y-3 rounded-lg border border-border/70 bg-secondary/20 p-3">
              <div className="flex items-center gap-2 text-xs">
                <Badge variant={pendingAccess ? "outline" : session.state === "done" ? "default" : session.state === "failed" || session.state === "blocked" ? "destructive" : "secondary"}>
                  {pendingAccess && session.registrationResult ? t(resultLabelKey(session.registrationResult, undefined, session.verificationKind || session.upstream?.verification?.kind)) : stateLabel(session.state, t)}
                </Badge>
                <span className="text-muted-foreground">{session.email || label}</span>
                {sessionQuery.isFetching && <Spinner className="ml-auto" />}
              </div>
              {session.startup && <StartupProgress timing={session.startup} />}
              {pendingAccess && <VerificationNotice diagnostic={session} result={session.registrationResult}
                title={pendingTitle} note={pendingHelp} />}
              {canRebindPending && onRebind ? (
                <Button variant="outline" size="sm" onClick={onRebind}>{t("museRegister.modeRebind")}</Button>
              ) : null}
              <TaskPrompt key={session.sessionId} session={session} command={command} />
              {!pendingAccess && session.errorMessage && <p className="text-xs text-destructive">{session.errorMessage}</p>}
              {!pendingAccess && (done || session.errorMessage) && <UpstreamButton diagnostic={session} />}
              {session.state === "done" && session.result?.accountId === Number(accountId) ? (
                <p className="text-xs text-emerald-700 dark:text-emerald-300">{t("accounts.muse.reloginDone")}{session.result?.vmId ? ` · VM ${session.result.vmId}` : ""}</p>
              ) : null}
              {session.logs?.length ? (
                <pre className="max-h-40 overflow-auto whitespace-pre-wrap break-words rounded-md border border-border/70 bg-background/60 p-2 font-mono text-[11px] leading-5">{session.logs.join("\n")}</pre>
              ) : null}
            </div>
          ) : null}
        </div>
        <DialogFooter>
          {active && session && !canAct(session, "select_account") && canAct(session, "cancel") ? <Button variant="outline" onClick={() => command.run({ action: "cancel" })} disabled={busy}><XCircle />{t("museRegister.cancel")}</Button> : null}
          <Button variant="outline" onClick={onClose}>{t("common.close")}</Button>
          {done && onCheck && session.result?.accountId === Number(accountId) && <Button onClick={onCheck}>
            <MailCheck />{t("accounts.muse.checkBinding")}
          </Button>}
          {!active && !done && <Button onClick={() => startMutation.mutate()} disabled={busy || (askEmail && !address.trim())}>{startMutation.isPending ? <Spinner /> : <LogIn />}{t("accounts.muse.startRelogin")}</Button>}
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
