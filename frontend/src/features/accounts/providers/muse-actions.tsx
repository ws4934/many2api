import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { ArrowLeftRight, Copy, Gift, LogIn, MailCheck, RefreshCw, Send, XCircle } from "lucide-react";
import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { useNavigate } from "react-router-dom";
import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { DropdownMenuItem, DropdownMenuSeparator } from "@/components/ui/dropdown-menu";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Spinner } from "@/components/ui/spinner";
import { Textarea } from "@/components/ui/textarea";
import type { AccountUIContext } from "@/features/accounts/account-ui";
import type { AccountDTO } from "@/features/accounts/accounts-api";
import {
  cancelMuseLogin,
  checkMuseBinding,
  getMuseAccountInvite,
  getMuseLogin,
  redeemMuseAccountInvite,
  resendMuseLoginOTP,
  startMuseLogin,
  submitMuseLoginOTP,
  type MuseInviteOwnDTO,
  type MuseRegistrationSessionDTO,
} from "@/features/muse-register/muse-register-api";

const ACTION_EVENT = "muse-account-action";
const terminalStates = new Set(["done", "failed", "blocked", "cancelled"]);

type MuseAction = "login" | "invite" | "binding";
type MuseActionDetail = { action: MuseAction; account: AccountDTO };

function emitAction(action: MuseAction, account: AccountDTO) {
  window.dispatchEvent(new CustomEvent<MuseActionDetail>(ACTION_EVENT, { detail: { action, account } }));
}

export function MuseRowMenuItems({ account }: { account: AccountDTO; ctx: AccountUIContext }) {
  const { t } = useTranslation();
  const navigate = useNavigate();
  return (
    <>
      <DropdownMenuSeparator />
      <DropdownMenuItem onClick={() => emitAction("login", account)}>
        <LogIn />{t("accounts.muse.relogin")}
      </DropdownMenuItem>
      <DropdownMenuItem onClick={() => emitAction("binding", account)}>
        <MailCheck />{t("accounts.muse.checkBinding")}
      </DropdownMenuItem>
      <DropdownMenuItem onClick={() => navigate(`/muse-register?mode=rebind&accountId=${encodeURIComponent(account.id)}`)}>
        <ArrowLeftRight />{t("accounts.muse.rebind")}
      </DropdownMenuItem>
      <DropdownMenuItem onClick={() => emitAction("invite", account)}>
        <Gift />{t("accounts.muse.invite")}
      </DropdownMenuItem>
      <DropdownMenuSeparator />
    </>
  );
}

export function MuseDialogs({ ctx }: { ctx: AccountUIContext }) {
  const [active, setActive] = useState<MuseActionDetail | null>(null);
  useEffect(() => {
    const handler = (event: Event) => {
      const detail = (event as CustomEvent<MuseActionDetail>).detail;
      if (detail?.account && detail.action) setActive(detail);
    };
    window.addEventListener(ACTION_EVENT, handler);
    return () => window.removeEventListener(ACTION_EVENT, handler);
  }, []);
  if (!active) return null;
  if (active.action === "binding") {
    return <BindingDialog key={active.account.id} account={active.account} onClose={() => setActive(null)} />;
  }
  if (active.action === "login") {
    return <MuseLoginDialog key={`login-${active.account.id}`} account={active.account} onClose={() => setActive(null)} />;
  }
  return <MuseInviteDialog key={`invite-${active.account.id}`} account={active.account} ctx={ctx} onClose={() => setActive(null)} />;
}

function BindingDialog({ account, onClose }: { account: AccountDTO; onClose: () => void }) {
  const { t } = useTranslation();
  const check = useQuery({
    queryKey: ["muse-bindings", account.id], queryFn: ({ signal }) => checkMuseBinding(account.id, signal),
    gcTime: 0, staleTime: 0, retry: false, refetchOnReconnect: false, refetchOnWindowFocus: false,
  });
  const data = check.data;
  return (
    <Dialog open onOpenChange={(open) => { if (!open) onClose(); }}>
      <DialogContent className="sm:max-w-md">
        <DialogHeader>
          <DialogTitle>{t("accounts.muse.checkBinding")}</DialogTitle>
          <DialogDescription>{t("accounts.muse.bindingHelp")}</DialogDescription>
        </DialogHeader>
        {check.isFetching ? <Spinner className="mx-auto my-6" /> :
          check.isError || !data ? <p className="text-sm text-destructive" role="alert">{t("accounts.muse.bindingError")}</p> : (
            <div className="min-w-0 space-y-4">
              <div className="space-y-1.5 rounded-lg bg-muted/60 p-3">
                <div className="flex items-center justify-between gap-2">
                  <span className="text-xs text-muted-foreground">{t("accounts.muse.localEmail")}</span>
                  <Badge variant={data.localConfirmed ? "secondary" : "destructive"}>
                    {t(data.localConfirmed ? "accounts.muse.matches" : "accounts.muse.notConfirmed")}
                  </Badge>
                </div>
                <p className="break-all font-mono text-sm">{data.localEmail || "—"}</p>
              </div>
              <div>
                <h3 className="mb-1 text-xs text-muted-foreground">{t("accounts.muse.remoteEmails")}</h3>
                <ul className="max-h-60 divide-y overflow-y-auto">
                  {data.emails.map((item) => (
                    <li key={item.email} className="flex items-center justify-between gap-3 py-2">
                      <span className="break-all font-mono text-sm">{item.email}</span>
                      <span className={item.confirmed ? "shrink-0 text-xs text-green-700 dark:text-green-400" : "shrink-0 text-xs text-amber-600"}>
                        {t(item.confirmed ? "accounts.muse.confirmed" : "accounts.muse.unconfirmed")}
                      </span>
                    </li>
                  ))}
                </ul>
                {!data.emails.length && <p className="py-2 text-sm">{t("accounts.muse.noBindings")}</p>}
              </div>
            </div>
          )}
        <DialogFooter>
          <Button variant="outline" disabled={check.isFetching} onClick={() => void check.refetch()}><RefreshCw />{t("common.refresh")}</Button>
          <Button onClick={onClose}>{t("common.close")}</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

function stateLabel(state: string, t: (key: string) => string): string {
  const key = `museRegister.states.${state}`;
  const label = t(key);
  return label === key ? state : label;
}

function MuseLoginDialog({ account, onClose }: { account: AccountDTO; onClose: () => void }) {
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
      return state && terminalStates.has(state) ? false : 1500;
    },
  });
  const session = sessionQuery.data ?? lastSession;
  const done = session?.state === "done";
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
    }
  }, [done, queryClient]);

  const startMutation = useMutation({
    gcTime: 0, retry: false, networkMode: "always",
    mutationFn: () => startMuseLogin({
      accountId: Number(account.id), emailProvider: mode === "saved" ? "manual" : mode,
      savedAccount: mode === "saved" || undefined,
    }),
    onSuccess: (data) => {
      setSessionId(data.sessionId);
      showLogin(data);
      toast.success(t("accounts.muse.reloginStarted"));
    },
    onError: (error: Error) => toast.error(error.message),
  });
  const otpMutation = useMutation({
    gcTime: 0,
    networkMode: "always",
    mutationFn: (code: string) => submitMuseLoginOTP(sessionId as string, code),
    onSuccess: (data) => {
      showLogin(data);
      if (data.state === "done") toast.success(t("accounts.muse.reloginDone"));
      else if (data.state === "failed" || data.state === "blocked") toast.error(data.errorMessage || t("accounts.muse.reloginFailed"));
    },
    onError: (error: Error) => toast.error(error.message),
  });
  const resendMutation = useMutation({
    mutationFn: () => resendMuseLoginOTP(sessionId as string),
    onSuccess: (data) => {
      showLogin(data);
      if (data.errorMessage) toast.error(data.errorMessage);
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
      <DialogContent className="sm:max-w-lg">
        <DialogHeader>
          <DialogTitle>{t("accounts.muse.reloginTitle")}</DialogTitle>
          <DialogDescription>{t("accounts.muse.reloginDescription", { email: account.email || account.name })}</DialogDescription>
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
          {session ? (
            <div className="space-y-3 rounded-lg border border-border/70 bg-secondary/20 p-3">
              <div className="flex items-center gap-2 text-xs">
                <Badge variant={session.state === "done" ? "default" : session.state === "failed" || session.state === "blocked" ? "destructive" : "secondary"}>
                  {stateLabel(session.state, t)}
                </Badge>
                <span className="text-muted-foreground">{session.email || account.email}</span>
                {sessionQuery.isFetching && <Spinner className="ml-auto" />}
              </div>
              {session.state === "auto_waiting" ? (
                <p className="flex items-center gap-2 text-xs text-muted-foreground"><Spinner />{t("accounts.muse.loginAutoWaiting")}</p>
              ) : null}
              {session.manualFallback && <p role="status" className="text-xs text-muted-foreground">{t("museRegister.manualFallback")}</p>}
              {session.state === "awaiting_otp" ? (
                <div className="flex flex-wrap gap-2">
                  <Input className="min-w-28 flex-1" autoComplete="off" aria-label={t("museRegister.otpLabel")} disabled={busy} value={otp} onChange={(event) => setOtp(event.target.value.replace(/[^0-9]/g, "").slice(0, 8))} placeholder={t("museRegister.otpPlaceholder")} onKeyDown={(event) => { if (!busy && event.key === "Enter" && otp.trim()) otpMutation.mutate(otp.trim(), { onSettled: otpMutation.reset }); }} />
                  <Button onClick={() => otpMutation.mutate(otp.trim(), { onSettled: otpMutation.reset })} disabled={busy || !otp.trim()}>{otpMutation.isPending ? <Spinner /> : <Send />}{t("museRegister.submitOtp")}</Button>
                  <Button variant="outline" onClick={() => resendMutation.mutate()} disabled={busy}>{t("museRegister.resend")}</Button>
                </div>
              ) : null}
              {session.errorMessage ? <p className="text-xs text-destructive">{session.errorMessage}</p> : null}
              {session.state === "done" ? (
                <p className="text-xs text-emerald-700 dark:text-emerald-300">{t("accounts.muse.reloginDone")}{session.result?.vmId ? ` · VM ${session.result.vmId}` : ""}</p>
              ) : null}
              {session.logs?.length ? (
                <pre className="max-h-40 overflow-auto whitespace-pre-wrap break-words rounded-md border border-border/70 bg-background/60 p-2 font-mono text-[11px] leading-5">{session.logs.join("\n")}</pre>
              ) : null}
            </div>
          ) : null}
        </div>
        <DialogFooter>
          {active ? <Button variant="outline" onClick={() => cancelMutation.mutate()} disabled={busy}><XCircle />{t("museRegister.cancel")}</Button> : null}
          <Button variant="outline" onClick={onClose}>{t("common.close")}</Button>
          {!active && !done && <Button onClick={() => startMutation.mutate()} disabled={busy}>{startMutation.isPending ? <Spinner /> : <LogIn />}{t("accounts.muse.startRelogin")}</Button>}
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

function OwnInviteSummary({ own, t }: { own?: MuseInviteOwnDTO; t: (key: string, options?: Record<string, unknown>) => string }) {
  if (!own) return null;
  return (
    <div className="flex flex-wrap items-center gap-2 rounded-lg border border-primary/25 bg-primary/5 p-3 text-xs">
      <span className="text-muted-foreground">{t("accounts.muse.ownInvite")}</span>
      <code className="rounded bg-secondary/70 px-1.5 py-0.5 font-mono">{own.code}</code>
      <span className="text-muted-foreground">{t("accounts.muse.inviteQuota", { used: own.useCount, max: own.maxUses, remaining: own.remaining })}</span>
      <Button variant="ghost" size="sm" onClick={() => void navigator.clipboard?.writeText(own.code).then(() => toast.success(t("museRegister.copied"))).catch(() => undefined)}><Copy />{t("museRegister.copy")}</Button>
    </div>
  );
}

function MuseInviteDialog({ account, ctx, onClose }: { account: AccountDTO; ctx: AccountUIContext; onClose: () => void }) {
  const { t } = useTranslation();
  const queryClient = useQueryClient();
  const [codes, setCodes] = useState("");
  const [redeemedInvite, setRedeemedInvite] = useState<MuseInviteOwnDTO>();
  const inviteQuery = useQuery({
    gcTime: 0,
    queryKey: ["muse-account-invite", account.id],
    queryFn: () => getMuseAccountInvite(account.id),
  });
  const redeemMutation = useMutation({
    gcTime: 0,
    networkMode: "always",
    mutationFn: (list: string[]) => redeemMuseAccountInvite(account.id, list),
    onSuccess: (data) => {
      if (data.inviteCode) {
        setRedeemedInvite(data.ownInvite);
        toast.success(t("accounts.muse.inviteRedeemed", { code: data.inviteCode }));
      } else toast.error(data.reason ? t("accounts.muse.inviteFailed", { reason: data.reason }) : t("accounts.muse.inviteFailedGeneric"));
      setCodes("");
      void inviteQuery.refetch();
      void queryClient.invalidateQueries({ queryKey: ["accounts"] });
      ctx.invalidate();
    },
    onError: (error: Error) => toast.error(error.message),
  });
  const submit = () => {
    const list = codes.split(/[\n,;]+/).map((item) => item.trim()).filter(Boolean);
    if (!list.length) { toast.error(t("accounts.muse.inviteInputRequired")); return; }
    redeemMutation.mutate(list, { onSettled: redeemMutation.reset });
  };
  return (
    <Dialog open onOpenChange={(open) => { if (!open) onClose(); }}>
      <DialogContent className="sm:max-w-lg">
        <DialogHeader>
          <DialogTitle>{t("accounts.muse.inviteTitle")}</DialogTitle>
          <DialogDescription>{t("accounts.muse.inviteDescription", { email: account.email || account.name })}</DialogDescription>
        </DialogHeader>
        <div className="space-y-3">
          {inviteQuery.isPending ? <div className="flex items-center gap-2 text-xs text-muted-foreground"><Spinner />{t("common.loading")}</div> : null}
          {inviteQuery.isError ? <p className="text-xs text-destructive">{inviteQuery.error.message}</p> : null}
          {inviteQuery.data ? (
            <div className="space-y-2">
              <div className="flex items-center gap-2 text-xs">
                <span className="text-muted-foreground">{t("accounts.muse.inviteState")}</span>
                <Badge variant="secondary">{inviteQuery.data.inviteState || "-"}</Badge>
                <Button variant="ghost" size="sm" className="ml-auto" onClick={() => void inviteQuery.refetch()} disabled={inviteQuery.isFetching}><RefreshCw />{t("accounts.muse.refreshInvite")}</Button>
              </div>
            </div>
          ) : null}
          <OwnInviteSummary own={inviteQuery.data?.ownInvite ?? redeemedInvite} t={t} />
          <div className="space-y-1.5">
            <Label htmlFor="muse-invite-codes">{t("accounts.muse.inviteCodes")}</Label>
            <Textarea id="muse-invite-codes" rows={3} value={codes} onChange={(event) => setCodes(event.target.value)} placeholder={"0NOSWJ\nABC123"} />
            <p className="text-[11px] text-muted-foreground">{t("accounts.muse.inviteCodesHelp")}</p>
          </div>
        </div>
        <DialogFooter>
          <Button variant="outline" onClick={onClose}>{t("common.close")}</Button>
          <Button onClick={submit} disabled={redeemMutation.isPending}>{redeemMutation.isPending ? <Spinner /> : <Gift />}{t("accounts.muse.redeemInvite")}</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
