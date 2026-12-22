import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { LogIn, MailCheck, RefreshCw } from "lucide-react";
import { useState } from "react";
import { useTranslation } from "react-i18next";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { Spinner } from "@/components/ui/spinner";
import { MuseLoginDialog } from "./account-login-dialog";
import { VerificationNotice } from "./upstream-response";
import { privateMutation } from "./queries";
import { checkMuseBinding, museFailure, syncMuseBinding } from "./muse-register-api";

export function CheckBindingButton({ accountId, nodeId }: { accountId: string; nodeId?: string }) {
  const { t } = useTranslation();
  const [open, setOpen] = useState(false);
  return (
    <>
      <Button type="button" variant="outline" size="sm" onClick={() => setOpen(true)}>
        <MailCheck />{t("accounts.muse.checkBinding")}
      </Button>
      {open && <BindingDialog accountId={accountId} nodeId={nodeId} onClose={() => setOpen(false)} />}
    </>
  );
}

export function BindingDialog({ accountId, nodeId, onClose }: { accountId: string; nodeId?: string; onClose: () => void }) {
  const { t } = useTranslation();
  const queryClient = useQueryClient();
  const [target, setTarget] = useState("");
  const [login, setLogin] = useState(false);
  const sync = useMutation({
    ...privateMutation,
    mutationFn: ({ oldEmail, newEmail }: { oldEmail: string; newEmail: string }) => syncMuseBinding(accountId, oldEmail, newEmail, nodeId),
    onSuccess: (updated) => {
      queryClient.setQueryData(["muse-bindings", accountId, nodeId], updated);
      void queryClient.invalidateQueries({ queryKey: ["accounts"] });
      void queryClient.invalidateQueries({ queryKey: ["muse-email-pool"] });
      setTarget("");
    },
  });
  const check = useQuery({
    queryKey: ["muse-bindings", accountId, nodeId], queryFn: ({ signal }) => checkMuseBinding(accountId, signal, nodeId),
    enabled: !login, gcTime: 0, staleTime: 0, retry: false, refetchOnReconnect: false, refetchOnWindowFocus: false,
  });
  const data = check.data;
  const issue = museFailure(check.error);
  const needsLogin = issue?.errorCode === "accountscenter_login_required" || issue?.errorCode === "accountscenter_callback_failed";
  if (login) {
    return <MuseLoginDialog accountId={accountId} nodeId={nodeId} label={`#${accountId}`} onClose={onClose} onCheck={() => setLogin(false)} />;
  }
  return (
    <Dialog open onOpenChange={(open) => { if (!open && !sync.isPending) onClose(); }}>
      <DialogContent className="sm:max-w-md">
        <DialogHeader>
          <DialogTitle>{t("accounts.muse.checkBinding")}</DialogTitle>
          <DialogDescription>{t("accounts.muse.bindingHelp")}</DialogDescription>
        </DialogHeader>
        {check.isFetching ? <Spinner className="mx-auto my-6" /> :
          check.isError || !data ? (
            <div className="space-y-2" role="alert">
              {!issue?.upstream?.verification && <p className="text-sm text-destructive">{issue ? check.error?.message : t("accounts.muse.bindingError")}</p>}
              {issue && <VerificationNotice diagnostic={issue} />}
            </div>
          ) : (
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
                      {item.confirmed && item.email.toLowerCase() !== data.localEmail.toLowerCase() && (
                        <Button size="sm" variant="outline" disabled={sync.isPending} onClick={() => { sync.reset(); setTarget(item.email); }}>
                          {t("museRegister.syncBinding")}
                        </Button>
                      )}
                    </li>
                  ))}
                </ul>
                {!data.emails.length && <p className="py-2 text-sm">{t("accounts.muse.noBindings")}</p>}
              </div>
            </div>
          )}
        {target && data && !check.isFetching && !check.isError && (
          <div className="space-y-2 rounded-md border p-3 text-sm">
            <p className="break-all">{t("museRegister.syncHelp", { email: target })}</p>
            <div className="flex gap-2">
              <Button size="sm" disabled={sync.isPending} onClick={() => sync.mutate({ oldEmail: data.localEmail, newEmail: target })}>
                {sync.isPending && <Spinner />}{t("museRegister.confirmSync")}
              </Button>
              <Button size="sm" variant="outline" disabled={sync.isPending} onClick={() => setTarget("")}>{t("common.cancel")}</Button>
            </div>
          </div>
        )}
        {sync.error && <p role="alert" className="text-sm text-destructive">{sync.error.message}</p>}
        {sync.isSuccess && <p role="status" className="text-sm text-green-700 dark:text-green-400">{t("museRegister.syncDone")}</p>}
        <DialogFooter>
          <Button variant="outline" disabled={check.isFetching || sync.isPending} onClick={() => { setTarget(""); sync.reset(); void check.refetch(); }}><RefreshCw />{t("common.refresh")}</Button>
          <Button disabled={sync.isPending} onClick={onClose}>{t("common.close")}</Button>
          {needsLogin && !check.isFetching && <Button onClick={() => { sync.reset(); setTarget(""); setLogin(true); }}>
            <LogIn />{t("accounts.muse.relogin")}
          </Button>}
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
