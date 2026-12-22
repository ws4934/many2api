import { AlertCircle, CheckCircle2, ChevronDown, Circle, CircleStop } from "lucide-react";
import { useEffect, useState } from "react";
import type { TFunction } from "i18next";
import { useTranslation } from "react-i18next";

import { Spinner } from "@/components/ui/spinner";
import type { StartupTiming } from "./muse-register-api";
import { ProxyExit } from "./proxy-exit";
import { startupSteps } from "./startup-steps";

function probeError(code: string, t: TFunction) {
  const status = /^muse_proxy_connect_(\d{3})$/.exec(code);
  if (status) return "CONNECT " + status[1];
  switch (code) {
    case "muse_proxy_exit_unknown": return t("museRegister.startup.exitUnknown");
    case "muse_proxy_probe_timeout": return t("museRegister.startup.timeout");
    case "muse_proxy_probe_eof": return "EOF";
    case "muse_proxy_probe_reset": return t("museRegister.startup.reset");
    case "muse_proxy_probe_dns_failed": return t("museRegister.startup.dns");
    case "muse_proxy_probe_socks_network": return t("museRegister.startup.socksNetwork");
    case "muse_proxy_socks_auth": return t("museRegister.startup.proxyAuth");
    default: return t("museRegister.startup.probeFailed");
  }
}

export function StartupProgress({ timing }: { timing: StartupTiming }) {
  const { t } = useTranslation();
  const [tick, setTick] = useState(0);
  const { startedAt, observedAt, homeAt, inboxReadyAt, finishedAt, sent, proxyCheck, dispatchPending } = timing;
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
  const steps = startupSteps(timing);
  const changes = timing.proxyChecks?.filter((check) => check.sidChanged).length ?? 0;
  const proxyFailed = finishedAt && timing.proxyChecks?.length && timing.proxyChecks.every((check) => check.errorCode);
  const latest = timing.proxyChecks?.at(-1);
  const title = sent ? "complete" : dispatchPending ? "accepted" : proxyFailed ? "proxyStopped" : finishedAt ? "stopped" : "title";
  const heading = <>
    <span className="flex-1 font-medium">{t("museRegister.startup." + title)}</span>
    {changes > 0 && <span className="shrink-0 text-muted-foreground">{t("museRegister.startup.sidChanges", { times: changes })}</span>}
    <span className="shrink-0 tabular-nums">{seconds(now - startedAt)}</span>
  </>;
  const body = (
    <ol className="mt-2 space-y-2 border-t border-border/60 pt-2">
      {steps.map(({ label, name, start, end, warning, errorCode, exitIp, country }, index) => (
        <li key={index} className={"flex items-center gap-2 " + (!start || end ? "text-muted-foreground" : "text-foreground")}>
          {warning ? <AlertCircle className="size-3.5 text-amber-600" /> :
            end ? <CheckCircle2 className="size-3.5 text-emerald-600" /> : !start ? <Circle className="size-3.5" /> :
            finishedAt ? <CircleStop className="size-3.5" /> : <Spinner className="size-3.5" />}
          <span className="min-w-0 flex-1 wrap-anywhere leading-5">
            {t("museRegister.startup." + label)}
            {name && <span> · {name}</span>}
            {exitIp && <ProxyExit exitIp={exitIp} country={country} />}
            {errorCode && <span className="ml-2 font-medium text-amber-700 dark:text-amber-400">{probeError(errorCode, t)}</span>}
          </span>
          <span className="shrink-0 tabular-nums">{start ? seconds((end ?? now) - start) : "—"}</span>
        </li>
      ))}
    </ol>
  );
  return <div className="rounded-lg border border-border/70 bg-secondary/20 px-3 py-2.5 text-xs">
    {sent || dispatchPending ? <details className="group peer">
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
    {(sent || dispatchPending) && latest?.exitIp && (
      <div className="mt-1 peer-open:hidden">
        <ProxyExit exitIp={latest.exitIp} country={latest.country} />
      </div>
    )}
  </div>;
}
