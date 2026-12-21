import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";

import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip";
import { QuotaNotSynced } from "@/features/accounts/account-cells";
import { type ProviderAccountUI } from "@/features/accounts/account-ui";
import type { AccountDTO } from "@/features/accounts/accounts-api";
import { MuseDialogs, MuseRowMenuItems } from "@/features/accounts/providers/muse-actions";
import { formatDateTime, formatNumber } from "@/shared/lib/format";

function Cooldown({ until, reason, locale }: { until: string; reason?: string; locale: string }) {
  const { t } = useTranslation();
  const [now, setNow] = useState(Date.now);
  const remaining = Date.parse(until) - now;
  useEffect(() => {
    if (!(remaining > 0)) return;
    const timer = setTimeout(() => setNow(Date.now()), Math.min(60000, remaining));
    return () => clearTimeout(timer);
  }, [remaining]);
  if (!(remaining > 0)) return null;
  const label = reason === "muse_image_limit" ? t("accounts.muse.imageLimited")
    : reason === "muse_video_7d_limit" ? t("accounts.muse.videoWeekLimited")
    : reason === "muse_video_limit" ? t("accounts.muse.videoLimited") : t("accounts.muse.cooling");
  const minutes = Math.ceil(remaining / 60000);
  const delay = minutes >= 1440
    ? t("accounts.muse.daysHours", { days: Math.floor(minutes / 1440), hours: Math.floor(minutes / 60) % 24 })
    : minutes >= 60
      ? t("accounts.muse.hoursMinutes", { hours: Math.floor(minutes / 60), minutes: minutes % 60 })
      : t("accounts.muse.minutes", { minutes });
  return (
    <time dateTime={until} className="text-amber-700 dark:text-amber-400" title={t("accounts.muse.nextProbe", { time: formatDateTime(until, locale) })}>
      {t("accounts.muse.retry", { reason: label, delay })}
    </time>
  );
}

function MuseQuota({ account, locale }: { account: AccountDTO; locale: string }) {
  const { t } = useTranslation();
  const weekly = account.quotaWindows?.find((w) => w.mode === "weekly_usage");
  const extra = account.quotaWindows?.find((w) => w.mode === "muse_extra_tokens");
  const usage = account.museMedia;
  // Older snapshots may lack a fractional usage percentage.
  const remaining = weekly && weekly.remaining > 0 && weekly.usagePercent > 0 ? Math.max(0, 100 - weekly.usagePercent) : weekly?.remaining ?? 0;
  const useExtra = weekly && remaining === 0 && extra && extra.remaining > 0;
  const percent = remaining > 0 && remaining < 0.01 ? "<0.01" : formatNumber(remaining, locale);
  return (
    <div className="flex w-full min-w-0 flex-col gap-1 text-xs tabular-nums text-muted-foreground">
      {weekly ? (
        <Tooltip>
          <TooltipTrigger asChild>
            <button type="button" className="w-full text-left">
              <span className="flex justify-between gap-1">
                <span>{t("accounts.muse.weekly")}</span>
                <span>{percent}%</span>
              </span>
              <span className="mt-1 block h-1.5 overflow-hidden rounded-full bg-muted">
                <span className="block h-full bg-primary" style={{ width: `${remaining}%` }} />
              </span>
            </button>
          </TooltipTrigger>
          <TooltipContent>
            {weekly.resetAt ? t("accounts.quotaResetAt", { time: formatDateTime(weekly.resetAt, locale) }) : t("accounts.quotaResetUnknown")}
          </TooltipContent>
        </Tooltip>
      ) : <QuotaNotSynced />}
      {extra && (
        <span title={formatNumber(extra.remaining, locale)}>
          {t(useExtra ? "accounts.muse.usingExtra" : "accounts.muse.extra", { tokens: extra.remaining.toLocaleString(locale, { notation: "compact", maximumFractionDigits: 2 }) })}
        </span>
      )}
      {usage && <span title={t("accounts.muse.outputsHint")}>{t("accounts.muse.outputs", { images: usage.images24h, videos: usage.videos24h, week: usage.videos7d })}</span>}
      {usage?.imageCooldownUntil && <Cooldown until={usage.imageCooldownUntil} reason={usage.imageCooldownReason} locale={locale} />}
      {usage?.videoCooldownUntil && <Cooldown until={usage.videoCooldownUntil} reason={usage.videoCooldownReason} locale={locale} />}
    </div>
  );
}

export const museAccountUI: Partial<ProviderAccountUI> = {
  QuotaCell: MuseQuota,
  RowMenuItems: MuseRowMenuItems,
  Dialogs: MuseDialogs,
  importTexts: {
    quickImport: "accounts.muse.quickImport",
    file: "accounts.importFile",
    title: "accounts.quickImportProviderTitle",
    description: "accounts.muse.quickImportDescription",
    tokens: "accounts.muse.tokens",
    placeholder: "accounts.muse.tokenPlaceholder",
    filename: "muse-accounts.txt",
  },
  blockingQuotaMode: "weekly_usage",
};
