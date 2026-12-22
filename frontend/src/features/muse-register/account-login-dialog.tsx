import { canAct } from "./task-actions";
import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { LogIn, MailCheck, Send, XCircle } from "lucide-react";
import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Spinner } from "@/components/ui/spinner";
import { MetaAccountChoice } from "./meta-account-choice";
import { StartupProgress } from "./startup-progress";
import { UpstreamButton } from "./upstream-response";
import { stateLabel } from "./queries";
import {
  cancelMuseLogin, getMuseLogin, museFailure, resendMuseLoginOTP, selectMuseAccount, startMuseLogin, submitMuseLoginOTP,
  type MuseRegistrationSessionDTO,
} from "./muse-register-api";

const terminalStates = new Set(["done", "failed", "blocked", "cancelled"]);

export function MuseLoginDialog({ accountId, label, onClose, onCheck }: {
  accountId: string;
  label: string;
  onClose: () => void;
  onCheck?: () => void;
}) {
  const { t } = useTranslation();
  const queryClient = useQueryClient();
  const [mode, setMode] = useState<"auto" | "manual" | "saved">("auto");
  const [sessionId, setSessionId] = useState<string | null>(null);
  const [lastSession, setLastSession] = useState<MuseRegistrationSessionDTO | null>(null);
  const [otp, setOtp] = useState("");

  const sessionQuery = useQuery({
    gcTime: 0,
    queryKey: ["muse-login", sessionId],
    queryFn: ({ signal }) => getMuseLogin(sessionId as string, signal),
    enabled: Boolean(sessionId),
    refetchInterval: (query) => {
      const state = query.state.data?.state;
      if (state === "starting" || state === "sending_otp") return 750;
      return state && terminalStates.has(state) ? false : 1500;
    },
  });
  const session = sessionQuery.data ?? lastSession;
  const done = session?.state === "done";
  const pendingAccess = done && session.registrationResult && session.registrationResult !== "success";
  function showLogin(data: MuseRegistrationSessionDTO) {
    const queryKey = ["muse-login", data.sessionId];
    void queryClient.cancelQueries({ queryKey, exact: true });
    queryClient.setQueriesData({ queryKey, exact: true }, data);
    setLastSession(data);
    setOtp("");
  }

  useEffect(() => {
    if (done) {
      void queryClient.invalidateQueries({ queryKey: ["accounts"] });
      void queryClient.invalidateQueries({ queryKey: ["muse-email-pool"] });
    }
  }, [done, queryClient]);

  const startMutation = useMutation({
    gcTime: 0, retry: false, networkMode: "always",
    mutationFn: () => startMuseLogin({
      accountId: Number(accountId), emailProvider: mode === "saved" ? "manual" : mode,
      savedAccount: mode === "saved" || undefined,
    }),
    onSuccess: (data) => {
      setSessionId(data.sessionId);
      showLogin(data);
      if (!data.startup) toast.success(t("accounts.muse.reloginStarted"));
    },
    onError: (error: Error) => { if (!museFailure(error)) toast.error(error.message); },
  });
  const otpMutation = useMutation({
    gcTime: 0,
    networkMode: "always",
    mutationFn: (input: string | { metaAccountId: string }) => typeof input === "string"
      ? submitMuseLoginOTP(sessionId as string, input)
      : selectMuseAccount(sessionId as string, true, input.metaAccountId),
    onSuccess: (data) => {
      showLogin(data);
      if (data.state === "done" && data.result?.accountId === Number(accountId)) toast.success(t("accounts.muse.reloginDone"));
      else if (data.state === "failed" || data.state === "blocked") toast.error(data.errorMessage || t("accounts.muse.reloginFailed"));
    },
    onError: (error: Error) => toast.error(error.message),
  });
  const resendMutation = useMutation({
    mutationFn: () => resendMuseLoginOTP(sessionId as string),
    onSuccess: (data) => {
      showLogin(data);
      if (data.errorMessage) toast.error(data.errorMessage);
      else if (data.startup?.dispatchPending) toast.info(t("museRegister.startup.accepted"));
      else toast.success(t("museRegister.resent"));
    },
    onError: (error: Error) => toast.error(error.message),
  });
  const cancelMutation = useMutation({
    mutationFn: () => cancelMuseLogin(sessionId as string),
    onSuccess: (data) => { showLogin(data); toast.success(t("museRegister.cancelled")); },
    onError: (error: Error) => toast.error(error.message),
  });

  const active = Boolean(sessionId) && !terminalStates.has(session?.state ?? "");
  const busy = startMutation.isPending || otpMutation.isPending || resendMutation.isPending || cancelMutation.isPending || session?.state === "confirming" || session?.state === "resending";

  return (
    <Dialog open onOpenChange={(open) => { if (!open) onClose(); }}>
      <DialogContent className="max-h-[90dvh] overflow-y-auto sm:max-w-lg">
        <DialogHeader>
          <DialogTitle>{t("accounts.muse.reloginTitle")}</DialogTitle>
          <DialogDescription>{t("accounts.muse.reloginDescription", { email: label })}</DialogDescription>
        </DialogHeader>
        <div className="space-y-3">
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
          {startMutation.isError && museFailure(startMutation.error) ? (
            <div role="alert" className="space-y-2 rounded-lg border border-destructive/25 bg-destructive/5 p-3 text-sm text-destructive">
              <p>{startMutation.error.message}</p>
              <UpstreamButton diagnostic={museFailure(startMutation.error)} />
            </div>
          ) : session ? (
            <div className="space-y-3 rounded-lg border border-border/70 bg-secondary/20 p-3">
              <div className="flex items-center gap-2 text-xs">
                <Badge variant={session.state === "done" ? "default" : session.state === "failed" || session.state === "blocked" ? "destructive" : "secondary"}>
                  {pendingAccess ? t(`museRegister.records.status.${session.registrationResult}`) : stateLabel(session.state, t)}
                </Badge>
                <span className="text-muted-foreground">{session.email || label}</span>
                {sessionQuery.isFetching && <Spinner className="ml-auto" />}
              </div>
              {session.startup && <StartupProgress timing={session.startup} />}
              {pendingAccess && <p role="status" className="text-xs text-amber-700 dark:text-amber-400">{t("museRegister.boundPending")}</p>}
              {canAct(session, "select_account") && (
                <MetaAccountChoice session={session} busy={busy}
                  onSelect={(metaAccountId) => otpMutation.mutate({ metaAccountId }, { onSettled: otpMutation.reset })}
                  onCancel={() => cancelMutation.mutate()} />
              )}
              {session.state === "auto_waiting" ? (
                <p className="flex items-center gap-2 text-xs text-muted-foreground"><Spinner />{t("accounts.muse.loginAutoWaiting")}</p>
              ) : null}
              {session.manualFallback && <p role="status" className="text-xs text-muted-foreground">{session.manualReason && session.manualReason + " · "}{t("museRegister.manualFallback")}</p>}
              {session.state === "awaiting_otp" && canAct(session, "submit_otp") ? (
                <div className="flex flex-wrap gap-2">
                  <Input className="min-w-28 flex-1" autoComplete="off" aria-label={t("museRegister.otpLabel")} disabled={busy} value={otp} onChange={(event) => setOtp(event.target.value.replace(/[^0-9]/g, "").slice(0, 8))} placeholder={t("museRegister.otpPlaceholder")} onKeyDown={(event) => { if (!busy && event.key === "Enter" && otp.trim()) otpMutation.mutate(otp.trim(), { onSettled: otpMutation.reset }); }} />
                  <Button onClick={() => otpMutation.mutate(otp.trim(), { onSettled: otpMutation.reset })} disabled={busy || !otp.trim()}>{otpMutation.isPending ? <Spinner /> : <Send />}{t("museRegister.submitOtp")}</Button>
                  <Button variant="outline" onClick={() => resendMutation.mutate()} disabled={busy || !canAct(session, "resend")}>{t("museRegister.resend")}</Button>
                </div>
              ) : null}
              {session.errorMessage ? <><p className="text-xs text-destructive">{session.errorMessage}</p><UpstreamButton diagnostic={session} /></> : null}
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
          {active && session && !canAct(session, "select_account") && canAct(session, "cancel") ? <Button variant="outline" onClick={() => cancelMutation.mutate()} disabled={busy}><XCircle />{t("museRegister.cancel")}</Button> : null}
          <Button variant="outline" onClick={onClose}>{t("common.close")}</Button>
          {done && onCheck && session.result?.accountId === Number(accountId) && <Button onClick={onCheck}>
            <MailCheck />{t("accounts.muse.checkBinding")}
          </Button>}
          {!active && !done && <Button onClick={() => startMutation.mutate()} disabled={busy}>{startMutation.isPending ? <Spinner /> : <LogIn />}{t("accounts.muse.startRelogin")}</Button>}
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
