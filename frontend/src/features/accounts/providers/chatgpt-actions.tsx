import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { AlertCircle, ArrowLeftRight, Check, Link, LogIn, XCircle } from "lucide-react";
import { useEffect, useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { DropdownMenuItem, DropdownMenuSeparator } from "@/components/ui/dropdown-menu";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Spinner } from "@/components/ui/spinner";
import { Tabs, TabsList, TabsTrigger } from "@/components/ui/tabs";
import type { AccountUIContext } from "@/features/accounts/account-ui";
import { completeAccountReauthorization, startAccountAuthorization, type AccountDTO } from "@/features/accounts/accounts-api";
import { EgressProxyProfiles, ProxyProfilePicker } from "@/features/settings/egress-proxy-profiles";
import { formatDateTime } from "@/shared/lib/format";
import { cn } from "@/shared/lib/cn";
import {
  cancelChatGPTRegistration,
  getChatGPTRegistration,
  getChatGPTRegistrationOptions,
  startChatGPTRelogin,
  submitChatGPTRegistrationOTP,
} from "@/features/chatgpt-register/chatgpt-register-api";

const ACTION_EVENT = "chatgpt-account-action";
const terminalStates = new Set(["done", "failed", "cancelled"]);

type ChatGPTAction = "login" | "convert";
type ChatGPTActionDetail = { action: ChatGPTAction; account: AccountDTO };

function emitAction(action: ChatGPTAction, account: AccountDTO) {
  window.dispatchEvent(new CustomEvent<ChatGPTActionDetail>(ACTION_EVENT, { detail: { action, account } }));
}

export function ChatGPTReloginMenuItems({ account }: { account: AccountDTO; ctx: AccountUIContext }) {
  const { t } = useTranslation();
  return (
    <>
      <DropdownMenuSeparator />
      <DropdownMenuItem disabled={!account.email} onClick={() => emitAction("login", account)}>
        <LogIn />{t("accounts.chatgpt.relogin")}
      </DropdownMenuItem>
      {account.credentialKind === "webSession" ? (
        <DropdownMenuItem disabled={!account.email} onClick={() => emitAction("convert", account)}>
          <ArrowLeftRight />{t("accounts.chatgpt.convertToOAuth")}
        </DropdownMenuItem>
      ) : null}
    </>
  );
}

export function ChatGPTReloginDialogs({ ctx }: { ctx: AccountUIContext }) {
  const [active, setActive] = useState<ChatGPTActionDetail | null>(null);
  useEffect(() => {
    const handler = (event: Event) => {
      const detail = (event as CustomEvent<ChatGPTActionDetail>).detail;
      if (detail?.account && (detail.action === "login" || detail.action === "convert")) setActive(detail);
    };
    window.addEventListener(ACTION_EVENT, handler);
    return () => window.removeEventListener(ACTION_EVENT, handler);
  }, []);
  if (!active) return null;
  return (
    <ChatGPTReloginDialog key={`${active.action}-${active.account.id}`} account={active.account} ctx={ctx}
      initialMethod={active.action === "convert" ? "otp" : "oauth"} convert={active.action === "convert"}
      onClose={() => setActive(null)} />
  );
}

type LoginMode = "auto" | "omnimail" | "icloud" | "manual";
type ReloginMethod = "oauth" | "otp";

function ChatGPTReloginDialog({ account, ctx, onClose, initialMethod = "oauth", convert = false }: {
  account: AccountDTO; ctx: AccountUIContext; onClose: () => void; initialMethod?: ReloginMethod; convert?: boolean;
}) {
  const { t, i18n } = useTranslation();
  const queryClient = useQueryClient();
  const [method, setMethod] = useState<ReloginMethod>(initialMethod);
  const [mode, setMode] = useState<LoginMode>("auto");
  const [proxyProfileId, setProxyProfileId] = useState("");
  const [proxyLibrary, setProxyLibrary] = useState<{ create: boolean } | null>(null);
  const [taskId, setTaskId] = useState<string | null>(null);
  const [code, setCode] = useState("");
  const [oauthSessionId, setOAuthSessionId] = useState<string | null>(null);
  const [oauthAuthorizeUrl, setOAuthAuthorizeUrl] = useState("");
  const [oauthExpiresAt, setOAuthExpiresAt] = useState("");
  const [oauthCallback, setOAuthCallback] = useState("");
  const [oauthDone, setOAuthDone] = useState(false);
  const notifiedRef = useRef(false);

  const optionsQuery = useQuery({
    queryKey: ["chatgpt-registration-options"],
    queryFn: getChatGPTRegistrationOptions,
    staleTime: 60_000,
    retry: false,
  });
  const options = optionsQuery.data;
  const omniAvailable = options ? options.omniMailConfigured : true;
  const iCloudAvailable = options ? options.iCloudConfigured : true;

  const startMutation = useMutation({
    mutationFn: () => startChatGPTRelogin({
      accountId: account.id,
      emailProvider: mode === "auto" ? undefined : mode,
      proxyProfileId: proxyProfileId || undefined,
    }),
    onSuccess: (data) => {
      notifiedRef.current = false;
      setTaskId(data.id);
      setCode("");
    },
    onError: (error: Error) => toast.error(error.message),
  });

  const taskQuery = useQuery({
    queryKey: ["chatgpt-relogin", taskId],
    queryFn: () => getChatGPTRegistration(taskId as string),
    enabled: !!taskId,
    gcTime: 0,
    retry: false,
    refetchInterval: (query) => {
      const task = query.state.data;
      return task && terminalStates.has(task.state) ? false : 1000;
    },
  });
  const task = taskQuery.data;
  const active = !!task && !terminalStates.has(task.state);
  const done = task?.state === "done";

  useEffect(() => {
    if (!done || notifiedRef.current) return;
    notifiedRef.current = true;
    toast.success(t(convert ? "accounts.chatgpt.convertDone" : "accounts.chatgpt.reloginDone"));
    void queryClient.invalidateQueries({ queryKey: ["accounts"] });
    ctx.invalidate();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [done]);

  const otpMutation = useMutation({
    mutationFn: () => submitChatGPTRegistrationOTP(taskId as string, code.trim()),
    onSuccess: () => {
      setCode("");
      void taskQuery.refetch();
    },
    onError: (error: Error) => toast.error(error.message),
  });

  const cancelMutation = useMutation({
    mutationFn: () => cancelChatGPTRegistration(taskId as string),
    onSuccess: () => { void taskQuery.refetch(); },
    onError: (error: Error) => toast.error(error.message),
  });

  const oauthStart = useMutation({
    mutationFn: () => startAccountAuthorization("chatgpt"),
    onSuccess: (data) => {
      setOAuthSessionId(data.sessionId);
      setOAuthAuthorizeUrl(data.authorizeUrl || "");
      setOAuthExpiresAt(data.expiresAt);
      setOAuthCallback("");
      setOAuthDone(false);
    },
    onError: (error: Error) => toast.error(error.message),
  });

  const oauthComplete = useMutation({
    mutationFn: () => completeAccountReauthorization("chatgpt", oauthSessionId as string, oauthCallback.trim(), account.id),
    onSuccess: (result) => {
      if (result.status !== "completed") return;
      setOAuthDone(true);
      setOAuthSessionId(null);
      setOAuthCallback("");
      toast.success(t("accounts.chatgpt.reloginOAuthDone"));
      void queryClient.invalidateQueries({ queryKey: ["accounts"] });
      ctx.invalidate();
    },
    onError: (error: Error) => toast.error(error.message),
  });

  const manualOTP = task?.state === "waiting_otp" && task.emailProvider === "manual";
  const oauthBusy = oauthStart.isPending || oauthComplete.isPending;
  const locked = method === "oauth"
    ? oauthBusy || !!oauthSessionId
    : active || startMutation.isPending || (!!taskId && !task);

  return (
    <>
      <Dialog open onOpenChange={(open) => { if (!open) onClose(); }}>
        <DialogContent className="max-h-[90dvh] overflow-y-auto sm:max-w-lg">
          <DialogHeader>
            <DialogTitle>{t(convert ? "accounts.chatgpt.convertTitle" : "accounts.chatgpt.reloginTitle")}</DialogTitle>
            <DialogDescription>{t(convert ? "accounts.chatgpt.convertDescription" : "accounts.chatgpt.reloginDescription", { email: account.email || account.name })}</DialogDescription>
          </DialogHeader>
          <Tabs value={method} onValueChange={(value) => setMethod(value as ReloginMethod)}>
            <TabsList className="grid w-full grid-cols-2">
              <TabsTrigger value="oauth" disabled={locked}>{t("accounts.chatgpt.reloginMethodOAuth")}</TabsTrigger>
              <TabsTrigger value="otp" disabled={locked}>{t("accounts.chatgpt.reloginMethodOtp")}</TabsTrigger>
            </TabsList>
          </Tabs>
          <div className="space-y-3">
            {method === "oauth" ? (
              <div className="space-y-3">
                <p className="text-xs leading-5 text-muted-foreground">{t("accounts.chatgpt.reloginOAuthHint")}</p>
                {oauthStart.isError ? <p role="alert" className="text-xs text-destructive">{oauthStart.error.message}</p> : null}
                {oauthSessionId ? (
                  <div className="space-y-3 rounded-lg border border-border/70 bg-secondary/20 p-3">
                    <Button type="button" variant="secondary" size="sm" disabled={!oauthAuthorizeUrl} onClick={() => window.open(oauthAuthorizeUrl, "_blank", "noopener,noreferrer")}>
                      <Link />{t("accounts.chatgpt.reloginOAuthOpen")}
                    </Button>
                    <div className="space-y-1.5">
                      <Label htmlFor="chatgpt-relogin-callback">{t("accounts.chatgpt.reloginOAuthCallback")}</Label>
                      <Input id="chatgpt-relogin-callback" autoComplete="off" spellCheck={false} placeholder="https://" value={oauthCallback}
                        onChange={(event) => setOAuthCallback(event.target.value)} disabled={oauthComplete.isPending} />
                      <p className="text-[11px] text-muted-foreground">{t("accounts.chatgpt.reloginOAuthExpires", { time: formatDateTime(oauthExpiresAt, i18n.language) })}</p>
                    </div>
                    {oauthComplete.isError ? <p role="alert" className="text-xs text-destructive">{oauthComplete.error.message}</p> : null}
                    <div className="flex flex-wrap gap-2">
                      <Button type="button" disabled={oauthComplete.isPending || !oauthCallback.trim()} onClick={() => oauthComplete.mutate()}>
                        {oauthComplete.isPending ? <Spinner /> : <Check />}{t("accounts.chatgpt.reloginOAuthComplete")}
                      </Button>
                      <Button type="button" variant="outline" disabled={oauthBusy} onClick={() => { setOAuthSessionId(null); setOAuthCallback(""); oauthStart.mutate(); }}>
                        {t("accounts.chatgpt.reloginOAuthRestart")}
                      </Button>
                    </div>
                  </div>
                ) : (
                  <div className="space-y-2">
                    <Button type="button" disabled={oauthStart.isPending} onClick={() => oauthStart.mutate()}>
                      {oauthStart.isPending ? <Spinner /> : <Link />}{t("accounts.chatgpt.reloginOAuthStart")}
                    </Button>
                    {oauthDone ? <p className="text-xs text-emerald-700 dark:text-emerald-300">{t("accounts.chatgpt.reloginOAuthDone")}</p> : null}
                  </div>
                )}
              </div>
            ) : (
              <>
                {convert ? <p className="text-xs leading-5 text-muted-foreground">{t("accounts.chatgpt.convertHint")}</p> : null}
                <div className="space-y-1.5">
                  <Label htmlFor="chatgpt-relogin-provider">{t("chatgptRegister.emailProvider")}</Label>
                  <select id="chatgpt-relogin-provider" className="h-9 w-full rounded-md border border-input bg-background px-3 text-sm"
                    value={mode} onChange={(event) => setMode(event.target.value as LoginMode)} disabled={locked}>
                    <option value="auto">{t("accounts.chatgpt.reloginProviderAuto")}</option>
                    <option value="icloud" disabled={!iCloudAvailable}>{t("chatgptRegister.providers.icloud")}</option>
                    <option value="omnimail" disabled={!omniAvailable}>{t("chatgptRegister.providers.omnimail")}</option>
                    <option value="manual">{t("chatgptRegister.providers.manual")}</option>
                  </select>
                  {mode === "auto" ? <p className="text-xs text-muted-foreground">{t("accounts.chatgpt.reloginProviderAutoHint")}</p> : null}
                  {mode === "manual" ? <p className="text-xs text-muted-foreground">{t("accounts.chatgpt.reloginManualHint")}</p> : null}
                </div>
                <div className="space-y-1.5">
                  <div className="flex items-center justify-between gap-2">
                    <Label htmlFor="chatgpt-relogin-proxy">{t("chatgptRegister.proxy")}</Label>
                    <Button type="button" variant="link" className="h-auto px-0 text-xs" disabled={locked} onClick={() => setProxyLibrary({ create: false })}>
                      {t("egressProxyProfiles.libraryTitle")}
                    </Button>
                  </div>
                  <div className={cn(locked && "pointer-events-none opacity-60")}>
                    <ProxyProfilePicker id="chatgpt-relogin-proxy" usage="task" emptyLabel={t("chatgptRegister.direct")}
                      value={proxyProfileId} onChange={setProxyProfileId} onCreate={() => setProxyLibrary({ create: true })} />
                  </div>
                </div>

                {startMutation.isError ? <p role="alert" className="text-xs text-destructive">{startMutation.error.message}</p> : null}
                {taskQuery.isError ? <p className="text-xs text-destructive">{taskQuery.error.message}</p> : null}
                {task ? (
                  <div className="space-y-3 rounded-lg border border-border/70 bg-secondary/20 p-3">
                    <div className="flex items-center gap-2 text-xs">
                      <Badge variant={task.state === "done" ? "default" : task.state === "failed" ? "destructive" : task.state === "cancelled" ? "outline" : "secondary"}>
                        {t(`chatgptRegister.states.${task.state}`, { defaultValue: task.state })}
                      </Badge>
                      <span className="truncate text-muted-foreground">{task.email || account.email || account.name}</span>
                      {taskQuery.isFetching ? <Spinner className="ml-auto" /> : null}
                    </div>
                    <div className="flex flex-wrap items-center gap-x-4 gap-y-1 text-xs text-muted-foreground">
                      <span>{t("chatgptRegister.step")}: {task.step || "-"}</span>
                      <span>{t("chatgptRegister.createdAt")}: {formatDateTime(task.createdAt, i18n.language)}</span>
                    </div>
                    {task.error ? (
                      <div role="alert" className="flex items-start gap-2 rounded-md border border-destructive/25 bg-destructive/5 p-2.5 text-xs text-destructive">
                        <AlertCircle className="mt-0.5 size-3.5 shrink-0" />
                        <div className="min-w-0 space-y-1">
                          <div className="font-medium">{t("chatgptRegister.upstreamError")}</div>
                          <pre className="max-h-40 overflow-auto whitespace-pre-wrap break-all font-mono text-[11px] leading-5">{task.error}</pre>
                        </div>
                      </div>
                    ) : null}
                    {manualOTP ? (
                      <div className="flex items-center gap-2">
                        <Input value={code} onChange={(event) => setCode(event.target.value)} placeholder={t("chatgptRegister.otpPlaceholder")}
                          inputMode="numeric" autoComplete="one-time-code" disabled={otpMutation.isPending} />
                        <Button type="button" disabled={otpMutation.isPending || !code.trim()} onClick={() => otpMutation.mutate()}>
                          {otpMutation.isPending ? <Spinner /> : <Check />}{t("chatgptRegister.submitOtp")}
                        </Button>
                      </div>
                    ) : null}
                    {task.logs?.length ? (
                      <div>
                        <div className="mb-1 text-[11px] text-muted-foreground">{t("chatgptRegister.taskLogs")}</div>
                        <pre className="max-h-40 overflow-auto whitespace-pre-wrap break-all rounded-md border border-border/70 bg-background/60 p-2 font-mono text-[11px] leading-5">{task.logs.join("\n")}</pre>
                      </div>
                    ) : null}
                    {done ? <p className="text-xs text-emerald-700 dark:text-emerald-300">{t(convert ? "accounts.chatgpt.convertDone" : "accounts.chatgpt.reloginDone")}</p> : null}
                  </div>
                ) : null}
              </>
            )}
          </div>
          <DialogFooter>
            {method === "otp" ? (
              <>
                {active ? (
                  <Button variant="outline" onClick={() => cancelMutation.mutate()} disabled={cancelMutation.isPending}>
                    <XCircle />{t("common.cancel")}
                  </Button>
                ) : null}
                <Button variant="outline" onClick={onClose}>{t("common.close")}</Button>
                {!taskId || task?.state === "failed" || task?.state === "cancelled" ? (
                  <Button onClick={() => startMutation.mutate()} disabled={startMutation.isPending}>
                    {startMutation.isPending ? <Spinner /> : <LogIn />}{t(convert ? "accounts.chatgpt.convertStart" : "accounts.chatgpt.startRelogin")}
                  </Button>
                ) : null}
              </>
            ) : (
              <Button variant="outline" onClick={onClose}>{t("common.close")}</Button>
            )}
          </DialogFooter>
        </DialogContent>
      </Dialog>
      {proxyLibrary ? (
        <EgressProxyProfiles open startCreating={proxyLibrary.create}
          onOpenChange={(open) => { if (!open) setProxyLibrary(null); }}
          onCreated={(profile) => { setProxyProfileId(profile.id); setProxyLibrary(null); }} />
      ) : null}
    </>
  );
}
