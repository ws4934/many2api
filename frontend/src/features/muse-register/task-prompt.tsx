import { CheckCircle2 } from "lucide-react";
import { useId, useState } from "react";
import { useTranslation } from "react-i18next";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Spinner } from "@/components/ui/spinner";
import { MetaAccountChoice } from "./meta-account-choice";
import type { MuseBatchItemDTO, MuseRegistrationSessionDTO } from "./muse-register-api";
import { canAct } from "./task-actions";
import type { useTaskCommand } from "./use-task-command";

function LoginDecision({ submitting, onLogin, onCancel, batch }: {
  submitting: boolean; onLogin: () => void; onCancel?: () => void; batch?: boolean;
}) {
  const { t } = useTranslation();
  return (
    <div className="space-y-2 rounded-lg border border-primary/25 bg-primary/5 p-3 text-sm">
      <p role="status" className="font-medium">{t("museRegister.loginFlowPrompt")}</p>
      <p className="leading-6 text-muted-foreground">{t("museRegister.existingHelp")}</p>
      <div className="flex flex-wrap gap-2 pt-1">
        <Button size="sm" disabled={submitting} onClick={onLogin}>{submitting && <Spinner />}{t("museRegister.continueLogin")}</Button>
        {onCancel && <Button size="sm" variant="outline" disabled={submitting} onClick={onCancel}>{t(batch ? "museRegister.skipItem" : "common.cancel")}</Button>}
      </div>
    </div>
  );
}

// Scope the code to the visible prompt. Expiry, cancellation and a session
// change all unmount the input, including any unsubmitted digits.
function CodeInput({ busy, pending, onSubmit, onResend }: {
  busy: boolean;
  pending: boolean;
  onSubmit: (code: string) => void;
  onResend?: () => void;
}) {
  const { t } = useTranslation();
  const [otp, setOtp] = useState("");
  const inputId = useId();
  return (
    <form onSubmit={(event) => {
      event.preventDefault();
      if (!busy && otp) {
        onSubmit(otp);
        setOtp("");
      }
    }}>
      <Label htmlFor={inputId} className="mb-1.5 block text-xs">{t("museRegister.otpLabel")}</Label>
      <div className="flex flex-wrap gap-2">
        <Input className="min-w-24 flex-1" id={inputId} value={otp} disabled={busy} autoComplete="off" onChange={(event) => setOtp(event.target.value.replace(/[^0-9]/g, "").slice(0, 8))} placeholder={t("museRegister.otpPlaceholder")} />
        <Button type="submit" disabled={busy || !otp}>{pending ? <Spinner /> : <CheckCircle2 />}{t("museRegister.submitOtp")}</Button>
        {onResend ? <Button type="button" variant="outline" onClick={() => { setOtp(""); onResend(); }} disabled={busy}>{t("museRegister.resend")}</Button> : null}
      </div>
    </form>
  );
}

export function TaskPrompt({ session, command, disabled }: {
  session: MuseRegistrationSessionDTO | MuseBatchItemDTO;
  command: ReturnType<typeof useTaskCommand>;
  disabled?: boolean;
}) {
  const { t } = useTranslation();
  const batch = "index" in session;
  const { pending, run } = command;
  const submitting = disabled || command.submitting;
  const onCancel = canAct(session, "cancel") ? () => run({ action: "cancel" }) : undefined;
  const onLogin = () => run({ action: "approve_login" });
  const onSelectAccount = (metaAccountId: string) => run({ action: "select_account", metaAccountId });
  const onSubmit = (code: string) => run({ action: "submit_otp", code });
  const onResend = canAct(session, "resend") ? () => run({ action: "resend" }) : undefined;
  return (
    <>
      {canAct(session, "select_account") && (
        <MetaAccountChoice session={session} busy={submitting} onSelect={onSelectAccount} onCancel={onCancel} cancelLabel={batch ? t("museRegister.skipItem") : undefined} />
      )}
      {canAct(session, "approve_login") && (
        <LoginDecision batch={batch} submitting={submitting} onLogin={onLogin} onCancel={onCancel} />
      )}
      {canAct(session, "submit_otp") ? (
        <div className="rounded-lg border border-border/70 bg-secondary/25 p-3">
          {("manualFallback" in session && session.manualFallback || batch && session.state === "awaiting_otp") && <p role="status" className="mb-2 text-xs text-muted-foreground">{session.manualReason && session.manualReason + " · "}{t("museRegister.manualFallback")}</p>}
          {session.state === "auto_waiting" ? (
            <>
              <p className="flex items-center gap-2 text-xs text-muted-foreground"><Spinner />{t("museRegister.autoWaiting")}</p>
              <details key={session.sessionId} className="mt-2 text-xs">
                <summary className="mb-2 cursor-pointer">{t("museRegister.providers.manual")}</summary>
                <CodeInput busy={submitting} pending={pending} onSubmit={onSubmit} onResend={onResend} />
              </details>
            </>
          ) : (
            <CodeInput
              key={session.sessionId}
              busy={submitting}
              pending={pending}
              onSubmit={onSubmit}
              onResend={onResend}
            />
          )}
        </div>
      ) : null}
      {batch && onCancel && !canAct(session, "approve_login") && !canAct(session, "select_account") && (
        <Button size="sm" variant="outline" disabled={submitting} onClick={onCancel}>{t("museRegister.skipItem")}</Button>
      )}
    </>
  );
}
