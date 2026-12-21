import { ChevronRight } from "lucide-react";
import { useTranslation } from "react-i18next";

import type { ConnectionPhase } from "@/shared/api/connection";
import { cn } from "@/shared/lib/cn";

function elapsed(ms: number) {
  return ms === 0 ? "<1 ms" : ms + " ms";
}

export function ConnectionPhases({ phases, failed = false }: { phases?: ConnectionPhase[]; failed?: boolean }) {
  const { t } = useTranslation();
  const last = phases?.at(-1);
  if (!phases || !last) return null;
  const longest = Math.max(1, ...phases.map((p) => p.durationMs));
  return (
    <details className="group/phases mt-1.5 text-xs text-foreground" onToggle={(event) => {
      if (event.currentTarget.open) event.currentTarget.scrollIntoView({ block: "nearest" });
    }}>
      <summary className="flex cursor-pointer list-none items-center gap-1 rounded-sm text-muted-foreground hover:text-foreground [&::-webkit-details-marker]:hidden">
        <ChevronRight className="size-3.5 shrink-0 transition-transform group-open/phases:rotate-90" />
        {failed ? (
          <span className="font-medium text-destructive">
            {t("connectionTrace.stopped", { stage: t("connectionTrace.stage." + last.stage), time: elapsed(last.durationMs) })}
          </span>
        ) : t("connectionTrace.details")}
      </summary>
      <dl className="mt-2 grid max-w-lg grid-cols-[auto_minmax(20px,1fr)_auto] items-center gap-x-3 gap-y-1.5 px-1 pb-1">
        {phases.map((phase, index) => {
          const stopped = failed && index === phases.length - 1;
          return (
            <div key={index} className={cn("contents", stopped && "font-medium text-destructive")}>
              <dt>{t("connectionTrace.stage." + phase.stage)}</dt>
              <dd className="col-span-2 grid grid-cols-subgrid items-center">
                <span aria-hidden className="h-1.5 overflow-hidden rounded-full bg-foreground/10">
                  <span className={cn("block h-full min-w-0.5 rounded-full", stopped ? "bg-destructive" : "bg-foreground/45")}
                    style={{ width: (phase.durationMs / longest) * 100 + "%" }} />
                </span>
                <span className="text-right tabular-nums">{elapsed(phase.durationMs)}</span>
              </dd>
            </div>
          );
        })}
      </dl>
    </details>
  );
}
