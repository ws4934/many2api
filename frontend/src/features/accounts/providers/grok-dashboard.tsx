import { useMutation } from "@tanstack/react-query";
import { useEffect, useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import { toast } from "sonner";

import { AlertDialog, AlertDialogAction, AlertDialogCancel, AlertDialogContent, AlertDialogDescription, AlertDialogFooter, AlertDialogHeader, AlertDialogTitle } from "@/components/ui/alert-dialog";
import { Spinner } from "@/components/ui/spinner";
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip";
import { accountTaskKey, type AccountUIContext } from "@/features/accounts/account-ui";
import { isAbortError } from "@/shared/api/client";
import { refreshDashboardQuotas, type AccountTaskProgressDTO, type DashboardQuotaDTO } from "@/features/accounts/accounts-api";
import { formatDateTime, formatNumber } from "@/shared/lib/format";

const currencyFormatters = new Map<string, Intl.NumberFormat>();

function formatUSDCents(cents: number, locale: string) {
  let formatter = currencyFormatters.get(locale);
  if (!formatter) {
    formatter = new Intl.NumberFormat(locale, { style: "currency", currency: "USD", currencyDisplay: "narrowSymbol" });
    currencyFormatters.set(locale, formatter);
  }
  return formatter.format(cents / 100);
}

export function DashboardQuota({ quota, locale }: { quota?: DashboardQuotaDTO; locale: string }) {
  const { t } = useTranslation();
  const label = t("dashboardQuota.weekly");
  if (!quota) {
    return <div className="mt-1 text-xs text-muted-foreground">{label} · {t("dashboardQuota.pending")}</div>;
  }
  const percent = quota.budgetCents > 0 ? quota.usedCents / quota.budgetCents * 100 : null;
  const usage = `${formatUSDCents(quota.usedCents, locale)} / ${formatUSDCents(quota.budgetCents, locale)}`;
  return (
    <Tooltip>
      <TooltipTrigger asChild>
        <span tabIndex={0} className="mt-1 flex cursor-help items-center justify-between gap-2 text-xs text-muted-foreground">
          <span className="truncate">{label} · {quota.planName}</span>
          <span className="shrink-0 tabular-nums">{usage}</span>
        </span>
      </TooltipTrigger>
      <TooltipContent>
        <div>{quota.planName} · {label} {usage}{percent !== null && ` (${formatNumber(percent, locale, 1)}%)`}</div>
        <div>{t("accounts.quotaResetAt", { time: formatDateTime(quota.resetAt, locale) })}</div>
        <div>{t("dashboardQuota.syncedAt", { time: formatDateTime(quota.syncedAt, locale) })}</div>
      </TooltipContent>
    </Tooltip>
  );
}

export function DashboardSyncDialog({ targets, ctx }: { targets: string[] | "all"; ctx: AccountUIContext }) {
  const { t } = useTranslation();
  const abortRef = useRef<AbortController | null>(null);
  const [progress, setProgress] = useState<AccountTaskProgressDTO | null>(null);
  useEffect(() => () => abortRef.current?.abort(), []);
  const sync = useMutation({
    mutationKey: accountTaskKey,
    mutationFn: () => {
      const controller = new AbortController();
      abortRef.current = controller;
      setProgress(null);
      return refreshDashboardQuotas(ctx.provider, targets, setProgress, controller.signal);
    },
    onSuccess: (result) => {
      ctx.closeTask();
      if (targets !== "all") ctx.clearSelection();
      toast.success(t("accounts.allBillingRefreshed", result));
    },
    onError: (error) => { if (!isAbortError(error)) ctx.showError(error); },
    onSettled: ctx.invalidate,
  });
  return (
    <AlertDialog open onOpenChange={(open) => { if (!open) ctx.closeTask(); }}>
      <AlertDialogContent>
        <AlertDialogHeader>
          <AlertDialogTitle>{targets === "all" ? t("dashboardQuota.syncAll") : t("dashboardQuota.syncSelected", { count: targets.length })}</AlertDialogTitle>
          <AlertDialogDescription>{t("dashboardQuota.syncDescription")}</AlertDialogDescription>
        </AlertDialogHeader>
        <AlertDialogFooter>
          <AlertDialogCancel>{t("common.cancel")}</AlertDialogCancel>
          <AlertDialogAction disabled={ctx.pending || sync.isPending} onClick={(event) => { event.preventDefault(); sync.mutate(); }}>
            {sync.isPending ? <><Spinner />{progress ? `${progress.completed} / ${progress.total}` : t("common.loading")}</> : t("dashboardQuota.sync")}
          </AlertDialogAction>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
  );
}
