import { ArrowRight, UserRound } from "lucide-react";
import { useTranslation } from "react-i18next";
import { Button } from "@/components/ui/button";
import { Spinner } from "@/components/ui/spinner";
import type { MuseRegistrationSessionDTO } from "./muse-register-api";
import { UpstreamButton } from "./upstream-response";

export function MetaAccountChoice({ session, busy, onSelect, onCancel, cancelLabel }: {
  session: Pick<MuseRegistrationSessionDTO, "metaAccounts" | "email" | "upstream">;
  busy: boolean;
  cancelLabel?: string;
  onSelect: (id: string) => void;
  onCancel?: () => void;
}) {
  const { t } = useTranslation();
  const accounts = session.metaAccounts ?? [];
  return (
    <section className="min-w-0 space-y-3 rounded-xl border bg-background p-3.5">
      <div className="space-y-1">
        <h3 className="text-sm font-semibold">{t("museRegister.metaTitle")}</h3>
        <p role="status" className="text-xs leading-5 text-muted-foreground">{t("museRegister.metaHelp")}</p>
      </div>
      {accounts.map((account, index) => (
        <div key={account.id} className="flex flex-wrap items-center gap-3 rounded-lg bg-muted/60 p-3">
          <span className="flex size-9 shrink-0 items-center justify-center rounded-full border bg-background"><UserRound className="size-4" /></span>
          <div className="min-w-0 flex-1 basis-32">
            <p className="break-all text-sm font-medium">{accounts.length > 1 ? t("museRegister.metaNumber", { number: index + 1 }) : session.email}</p>
            {account.profiles.map((profile, i) => (
              <p key={i} className="break-words text-xs leading-5 text-muted-foreground">{[profile.name, profile.platform].filter(Boolean).join(" · ")}</p>
            ))}
          </div>
          <Button type="button" size="sm" disabled={busy} onClick={() => onSelect(account.id)}>
            {t(accounts.length === 1 ? "museRegister.continueLogin" : "museRegister.metaContinue")}{busy && accounts.length === 1 ? <Spinner /> : <ArrowRight />}
          </Button>
        </div>
      ))}
      <div className="flex flex-wrap items-center justify-between gap-2">
        <UpstreamButton diagnostic={session} />
        {onCancel && <Button type="button" variant="outline" size="sm" onClick={onCancel} disabled={busy}>{cancelLabel ?? t("common.cancel")}</Button>}
      </div>
    </section>
  );
}
