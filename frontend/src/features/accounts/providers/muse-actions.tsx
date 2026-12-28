import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { ArrowLeftRight, Copy, Gift, LogIn, MailCheck, RefreshCw } from "lucide-react";
import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { useNavigate } from "react-router-dom";
import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { DropdownMenuItem, DropdownMenuSeparator } from "@/components/ui/dropdown-menu";
import { Label } from "@/components/ui/label";
import { Spinner } from "@/components/ui/spinner";
import { Textarea } from "@/components/ui/textarea";
import type { AccountUIContext } from "@/features/accounts/account-ui";
import { VerificationNotice } from "@/features/muse-register/upstream-response";
import { MuseLoginDialog } from "@/features/muse-register/account-login-dialog";
import { BindingDialog } from "@/features/muse-register/binding-dialog";
import type { AccountDTO } from "@/features/accounts/accounts-api";
import {
  museFailure,
  getMuseAccountInvite,
  redeemMuseAccountInvite,
  type MuseInviteOwnDTO,
} from "@/features/muse-register/muse-register-api";

const ACTION_EVENT = "muse-account-action";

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
  const navigate = useNavigate();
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
    return <BindingDialog key={active.account.id} accountId={active.account.id} onClose={() => setActive(null)} />;
  }
  if (active.action === "login") {
    const accountId = active.account.id;
    return <MuseLoginDialog key={`login-${accountId}`} accountId={accountId} label={active.account.email || active.account.name} email={active.account.email ?? ""}
      onClose={() => setActive(null)}
      onRebind={() => { setActive(null); navigate(`/muse-register?mode=rebind&accountId=${encodeURIComponent(accountId)}`); }} />;
  }
  return <MuseInviteDialog key={`invite-${active.account.id}`} account={active.account} ctx={ctx} onClose={() => setActive(null)} />;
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
    retry: false,
    refetchOnWindowFocus: false,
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
    onError: (error: Error) => {
      if (!museFailure(error)?.upstream?.verification) toast.error(error.message);
    },
  });
  const diagnostic = museFailure(redeemMutation.error ?? inviteQuery.error);
  const needsVerification = !!diagnostic?.upstream?.verification;
  const submit = () => {
    const list = codes.split(/[\n,;]+/).map((item) => item.trim()).filter(Boolean);
    if (!list.length) { toast.error(t("accounts.muse.inviteInputRequired")); return; }
    redeemMutation.mutate(list, {
      onSettled: (_, error) => {
        if (!museFailure(error)?.upstream?.verification) redeemMutation.reset();
      },
    });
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
          {inviteQuery.isError && !needsVerification && <p className="text-xs text-destructive">{inviteQuery.error.message}</p>}
          {diagnostic && <VerificationNotice diagnostic={diagnostic} />}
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
          <Button onClick={submit} disabled={redeemMutation.isPending || needsVerification}>{redeemMutation.isPending ? <Spinner /> : <Gift />}{t("accounts.muse.redeemInvite")}</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
