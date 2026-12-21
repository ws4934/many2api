import { useQuery } from "@tanstack/react-query";
import { MailCheck, RefreshCw } from "lucide-react";
import { useState } from "react";
import { useTranslation } from "react-i18next";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { Spinner } from "@/components/ui/spinner";
import { UpstreamButton } from "./upstream-response";
import { checkMuseBinding, museFailure } from "./muse-register-api";

export function CheckBindingButton({ accountId }: { accountId: string }) {
  const { t } = useTranslation();
  const [open, setOpen] = useState(false);
  return (
    <>
      <Button type="button" variant="outline" size="sm" onClick={() => setOpen(true)}>
        <MailCheck />{t("accounts.muse.checkBinding")}
      </Button>
      {open && <BindingDialog accountId={accountId} onClose={() => setOpen(false)} />}
    </>
  );
}

export function BindingDialog({ accountId, onClose }: { accountId: string; onClose: () => void }) {
  const { t } = useTranslation();
  const check = useQuery({
    queryKey: ["muse-bindings", accountId], queryFn: ({ signal }) => checkMuseBinding(accountId, signal),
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
          check.isError || !data ? (
            <div className="space-y-2" role="alert">
              <p className="text-sm text-destructive">{museFailure(check.error) ? check.error?.message : t("accounts.muse.bindingError")}</p>
              <UpstreamButton diagnostic={museFailure(check.error)} />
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
