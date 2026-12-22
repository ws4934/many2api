import { useQuery } from "@tanstack/react-query";
import { ArrowRight, Ban, ChartNoAxesColumn, Check, Clock3, LockKeyhole, RefreshCw, X } from "lucide-react";
import { useTranslation } from "react-i18next";

import { Button } from "@/components/ui/button";
import { Spinner } from "@/components/ui/spinner";
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip";
import { cn } from "@/shared/lib/cn";
import { getRegistrationStats, type RegistrationOutcome, type RegistrationStatsGroup, type RegistrationTotals } from "./muse-register-api";

const marks = {
  PRODUCT: { Icon: Check, color: "text-green-600 dark:text-green-400" },
  AGE_CHECKPOINT: { Icon: LockKeyhole, color: "text-amber-500 dark:text-amber-400" },
  WAITLIST: { Icon: Clock3, color: "text-amber-500 dark:text-amber-400" },
  BLOCKED: { Icon: Ban, color: "text-orange-600 dark:text-orange-400" },
  FAIL: { Icon: X, color: "text-red-500 dark:text-red-400" },
} as const;

function ResultMark({ outcome, small }: { outcome: RegistrationOutcome; small?: boolean }) {
  const { Icon, color } = marks[outcome];
  return <Icon aria-hidden className={cn(small ? "size-2.5" : "size-3.5", color)}
    strokeWidth={outcome === "PRODUCT" || outcome === "FAIL" ? 3.5 : 2.7} />;
}

function GroupResults({ group }: { group: RegistrationStatsGroup }) {
  const { t, i18n } = useTranslation();
  const name = group.id === "direct" ? t("museRegister.stats.direct") : group.name;
  return (
    <li className="grid grid-cols-[minmax(0,1fr)_auto] items-center gap-3 py-4 @4xl:grid-cols-[7rem_minmax(0,1fr)_5rem] @4xl:gap-4">
      <div className="min-w-0">
        <h3 className="break-words text-sm font-semibold [overflow-wrap:anywhere]">{name}</h3>
        <p className="mt-0.5 text-xs text-muted-foreground">{t("museRegister.stats.recent", { count: group.results.length })}</p>
      </div>
      {/* Fit 30 cells on a wide row; wrap to 15 on phones without hiding older results. */}
      <div className="col-span-2 row-start-2 min-w-0 @4xl:col-span-1 @4xl:col-start-2 @4xl:row-start-1">
        <ol aria-label={name} className="flex flex-wrap justify-end gap-1">
          {group.results.map(({ outcome, finishedAt }, i) => {
            const detail = `${t(`museRegister.stats.${outcome}`)} · ${new Date(finishedAt).toLocaleString(i18n.language)}`;
            return (
              <li key={`${finishedAt}-${i}`}
                className="min-w-0 max-w-7 basis-[calc((100%-36px)/10)] @xs:basis-[calc((100%-56px)/15)] @2xl:basis-[calc((100%-116px)/30)]">
                <Tooltip delayDuration={100}>
                  <TooltipTrigger asChild>
                    <button type="button" aria-label={detail}
                      className="flex h-7 w-full items-center @2xl:h-8 justify-center rounded-md border bg-background hover:bg-muted focus-visible:outline-2 focus-visible:-outline-offset-2 focus-visible:outline-ring">
                      <ResultMark outcome={outcome} />
                    </button>
                  </TooltipTrigger>
                  <TooltipContent collisionPadding={8}>{detail}</TooltipContent>
                </Tooltip>
              </li>
            );
          })}
        </ol>
      </div>
      <div className="col-start-2 row-start-1 text-right tabular-nums @4xl:col-start-3">
        <p className="text-base font-semibold leading-tight">{group.successRate}%</p>
        <p className="mt-0.5 whitespace-nowrap text-xs text-muted-foreground">{t("museRegister.stats.success", { count: group.successes })}</p>
      </div>
    </li>
  );
}

function Totals({ totals }: { totals: RegistrationTotals }) {
  const { t, i18n } = useTranslation();
  const format = (n: number) => n.toLocaleString(i18n.language);
  const metrics = [
    ["attempts", format(totals.total), ""],
    ["successful", format(totals.successes), marks.PRODUCT.color],
    ["unsuccessful", format(totals.unsuccessful), ""],
    ["rate", totals.total ? `${totals.successRate}%` : "—", ""],
  ];
  return (
    <section className="rounded-xl border bg-card text-card-foreground" aria-label={t("museRegister.stats.overview")}>
      <dl className="grid grid-cols-2 gap-y-4 py-4 @xl:grid-cols-4">
        {metrics.map(([key, value, color]) => (
          <div key={key} className="min-w-0 px-4 even:border-l @xl:not-first:border-l">
            <dt className="text-xs text-muted-foreground">{t(`museRegister.stats.${key}`)}</dt>
            <dd className={cn("mt-1 text-2xl font-semibold tracking-tight tabular-nums", color)}>{value}</dd>
          </div>
        ))}
      </dl>
      <div className="flex flex-wrap items-center gap-x-5 gap-y-2 border-t px-4 py-3 text-xs text-muted-foreground">
        <span>{t("museRegister.stats.breakdown")}</span>
        {([["FAIL", totals.failures], ["BLOCKED", totals.blocked ?? 0], ["AGE_CHECKPOINT", totals.checkpoints], ["WAITLIST", totals.waitlisted]] as const).map(([key, count]) => (
          <span key={key} className="inline-flex items-center gap-1.5">
            <ResultMark outcome={key} />{t(`museRegister.stats.${key}`)}
            <strong className="text-sm font-semibold tabular-nums text-foreground">{format(count)}</strong>
          </span>
        ))}
      </div>
    </section>
  );
}

export function RegistrationStats() {
  const { t } = useTranslation();
  const stats = useQuery({
    queryKey: ["muse-registration-stats"], queryFn: getRegistrationStats,
    staleTime: 0, refetchInterval: 15_000, refetchOnWindowFocus: true,
  });
  return (
    <div className="@container min-w-0 space-y-3">
      <div className="flex items-center justify-between gap-2">
        <h2 className="text-sm font-semibold">{t("museRegister.stats.overview")}</h2>
        <Button variant="ghost" size="sm" className="shrink-0" disabled={stats.isFetching} onClick={() => void stats.refetch()}>
          {stats.isFetching ? <Spinner /> : <RefreshCw />}{t("common.refresh")}
        </Button>
      </div>
      {stats.data && <Totals totals={stats.data.totals} />}
      <section className="overflow-hidden rounded-xl border bg-card text-card-foreground" aria-labelledby="muse-outcomes">
        <header className="flex flex-wrap items-center justify-between gap-x-6 gap-y-1 border-b px-4 py-3">
          <h2 id="muse-outcomes" className="text-sm font-semibold">{t("museRegister.stats.title")}</h2>
          <p className="text-xs leading-5 text-muted-foreground">{t("museRegister.stats.scope")}</p>
        </header>
        <div className="px-4">
          <div className="flex flex-wrap items-center gap-x-3 gap-y-2 border-b py-3 text-xs font-medium text-muted-foreground">
            <span className="mr-auto hidden @4xl:inline">{t("museRegister.stats.proxy")}</span>
            {(Object.keys(marks) as RegistrationOutcome[]).map((outcome) => (
              <span key={outcome} className="inline-flex items-center gap-1">
                <span className="grid size-4 place-items-center rounded border"><ResultMark outcome={outcome} small /></span>
                {t("museRegister.stats." + outcome)}
              </span>
            ))}
            <span className="inline-flex items-center gap-1 border-l pl-3">{t("museRegister.stats.latest")}<ArrowRight className="size-3" /></span>
            <span className="hidden w-20 text-right @4xl:block">{t("museRegister.stats.rate")}</span>
          </div>
          {stats.isPending && <div className="flex justify-center gap-2 py-12 text-sm text-muted-foreground"><Spinner />{t("common.loading")}</div>}
          {stats.isError && <div role="alert" className="flex items-center justify-center gap-3 py-6 text-sm text-destructive">
            {t("museRegister.stats.failed")}
            <Button size="sm" variant="outline" onClick={() => void stats.refetch()}>{t("common.retry")}</Button>
          </div>}
          {stats.isSuccess && !stats.data.groups.length && (
            <div className="flex flex-col items-center gap-2 py-12 text-center">
              <ChartNoAxesColumn className="mb-1 size-6 text-muted-foreground" />
              <p className="text-sm font-medium">{t("museRegister.stats.empty")}</p>
              <p className="text-xs text-muted-foreground">{t("museRegister.stats.emptyHint")}</p>
            </div>
          )}
          <ul className="divide-y">{stats.data?.groups.map((group) => <GroupResults key={group.id} group={group} />)}</ul>
        </div>
      </section>
      <p className="text-xs leading-5 text-muted-foreground">{t("museRegister.stats.rule")} {t("museRegister.stats.note")}</p>
    </div>
  );
}
