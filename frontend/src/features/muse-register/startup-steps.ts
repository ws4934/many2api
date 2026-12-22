import type { StartupTiming } from "./muse-register-api";

type StartupStep = {
  label: string;
  start?: number;
  end?: number;
  warning?: boolean;
  name?: string;
  errorCode?: string;
  exitIp?: string;
  country?: string;
};

function networkSteps(timing: StartupTiming): StartupStep[] {
  const { startedAt, homeAt, proxyChecks: checks = [], homeRetryAt, homeRetryReason, sidChanged } = timing;
  if (!timing.proxyCheck) return [{ label: "home", start: startedAt, end: homeAt }];

  // Old sessions only measured one combined proxy / homepage step.
  if (!checks.length && (homeAt || homeRetryAt || timing.finishedAt)) {
    if (!homeRetryAt) return [{ label: "proxy", start: startedAt, end: homeAt }];
    return [
      { label: homeRetryReason === "eof" ? "proxyEOF" : "proxyTimeout", start: startedAt, end: homeRetryAt, warning: true },
      { label: sidChanged ? "retrySID" : "retry", start: homeRetryAt, end: homeAt },
    ];
  }

  const steps: StartupStep[] = [];
  if (!checks.length) steps.push({ label: "probe", start: startedAt });
  let homeStart: number | undefined;
  let retryingHome = false;
  let retryAt = homeRetryAt;
  for (const [i, check] of checks.entries()) {
    steps.push({
      label: check.sidChanged ? "probeSID" : i ? "probeBackup" : "probe",
      start: check.startedAt, end: check.finishedAt, name: check.name,
      warning: !!check.errorCode, errorCode: check.errorCode,
      exitIp: check.exitIp, country: check.country,
    });
    if (check.errorCode || !check.finishedAt) continue;

    // A successful tunnel may still be followed by a failed homepage GET.
    // Keep that time separate from the next SID or backup's probe.
    const next = checks[i + 1];
    const retry = retryAt && retryAt >= check.finishedAt && (!next || retryAt <= next.startedAt);
    if (retry || next) {
      const reason = homeRetryReason === "eof" ? "homeEOF" : "homeTimeout";
      steps.push({ label: retry ? reason : "homeDisconnected", start: check.finishedAt, end: retry ? homeRetryAt : next.startedAt, warning: true });
      retryingHome = true;
      homeStart = !next ? homeRetryAt : undefined;
      if (retry) retryAt = undefined;
    } else {
      homeStart = check.finishedAt;
    }
  }
  steps.push({ label: retryingHome ? "reopenHome" : "home", start: homeStart, end: homeAt });
  return steps;
}

export function startupSteps(timing: StartupTiming): StartupStep[] {
  return [
    ...networkSteps(timing),
    { label: "mail", start: timing.proxyCheck ? timing.homeAt : timing.startedAt, end: timing.inboxReadyAt },
    { label: "auth", start: timing.homeAt, end: timing.authReadyAt },
    { label: "send", start: timing.sendingAt, end: timing.sent ? timing.finishedAt : undefined, warning: timing.dispatchPending },
  ];
}
