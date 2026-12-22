import { AlertCircle, CheckCircle2, ChevronDown, Circle, CircleStop } from "lucide-react";
import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";

import { Spinner } from "@/components/ui/spinner";
import type { StartupTiming } from "./muse-register-api";

export function StartupProgress({ timing }: { timing: StartupTiming }) {
  const { t } = useTranslation();
  const [tick, setTick] = useState(0);
  const { startedAt, observedAt, homeAt, inboxReadyAt, authReadyAt, sendingAt, finishedAt, sent } = timing;
  // Use server timestamps for all completed steps. Between polls advance
  // the displayed timer locally, independent of browser clock skew.
  useEffect(() => {
    if (finishedAt) return;
    const origin = performance.now();
    const timer = window.setInterval(() => setTick(observedAt + performance.now() - origin), 200);
    return () => window.clearInterval(timer);
  }, [finishedAt, observedAt]);
  const now = finishedAt ?? Math.max(observedAt, tick);
  const seconds = (ms: number) => `${(Math.max(0, ms) / 1000).toFixed(1)} ${t("museRegister.startup.unit")}`;
  const { proxyCheck, homeRetryAt, sidChanged, dispatchPending } = timing;
  const retryReason = timing.homeRetryReason === "eof" ? "proxyEOF" : "proxyTimeout";
  const steps = [
    [proxyCheck ? "proxy" : "home", startedAt, homeRetryAt ?? homeAt],
    ...(homeRetryAt ? [[sidChanged ? "retrySID" : "retry", homeRetryAt, homeAt] as const] : []),
    ["mail", proxyCheck ? homeAt : startedAt, inboxReadyAt],
    ["auth", homeAt, authReadyAt],
    ["send", sendingAt, sent ? finishedAt : undefined],
  ] as const;
  const heading = <>
    <span className="flex-1 font-medium">{t(sent ? "museRegister.startup.complete" : dispatchPending ? "museRegister.startup.accepted" : finishedAt ? "museRegister.startup.stopped" : "museRegister.startup.title")}</span>
    <span className="tabular-nums">{seconds(now - startedAt)}</span>
  </>;
  const body = (
    <ol className="mt-2 space-y-2 border-t border-border/60 pt-2">
      {steps.map(([key, start, end]) => (
        <li key={key} className={`flex items-center gap-2 ${!start || end ? "text-muted-foreground" : "text-foreground"}`}>
          {(key === "proxy" && homeRetryAt) || (key === "send" && dispatchPending) ? <AlertCircle className="size-3.5 text-amber-600" /> :
            end ? <CheckCircle2 className="size-3.5 text-emerald-600" /> : !start ? <Circle className="size-3.5" /> :
            finishedAt ? <CircleStop className="size-3.5" /> : <Spinner className="size-3.5" />}
          <span className="flex-1">{t(`museRegister.startup.${key === "proxy" && homeRetryAt ? retryReason : key}`)}</span>
          <span className="tabular-nums">{start ? seconds((end ?? now) - start) : "—"}</span>
        </li>
      ))}
    </ol>
  );
  return <div className="rounded-lg border border-border/70 bg-secondary/20 px-3 py-2.5 text-xs">
    {sent || dispatchPending ? <details className="group">
      <summary className="flex cursor-pointer list-none items-center gap-2">
        {dispatchPending ? <AlertCircle className="size-3.5 text-amber-600" /> : <CheckCircle2 className="size-3.5 text-emerald-600" />}{heading}
        <ChevronDown className="size-3.5 group-open:rotate-180" />
      </summary>
      {body}
    </details> : <>
      <div className="flex items-center gap-2">{heading}</div>
      {!proxyCheck && !finishedAt && !inboxReadyAt && !homeAt && <p className="mt-1 text-muted-foreground">{t("museRegister.startup.parallel")}</p>}
      {body}
    </>}
  </div>;
}
