import { useTranslation } from "react-i18next";
import type { MuseEmailPoolEntryDTO } from "./muse-register-api";

const tones: Record<string, string> = {
  available: "bg-emerald-500/10 text-emerald-700 dark:text-emerald-400",
  bound: "bg-blue-500/10 text-blue-700 dark:text-blue-400",
  reserved: "bg-blue-500/10 text-blue-700 dark:text-blue-400",
  invalid: "bg-destructive/10 text-destructive",
  review: "bg-amber-500/10 text-amber-800 dark:text-amber-400",
  cooldown: "bg-amber-500/10 text-amber-800 dark:text-amber-400",
};

export function MailboxStatus({ entry }: { entry?: MuseEmailPoolEntryDTO }) {
  const { t } = useTranslation();
  const state = entry?.state ?? (entry?.status === "used" ? "review" : "available");
  const reason = (state === "review" || state === "bound") && entry?.lastError;
  const missing = state === "available" && entry && !entry.hasCredential;
  const verification = reason && ["age", "face", "checkpoint"].includes(reason);
  const refused = reason === "blocked";
  const tone = refused ? tones.invalid : missing ? tones.invalid : reason === "waitlist" ? tones.review : verification ? "bg-violet-500/10 text-violet-700 dark:text-violet-400" : tones[state];
  const label = refused && state === "bound" ? t("museAccess.product.blocked")
    : reason === "waitlist" || verification || refused
    ? t(`museRegister.records.status.${reason}`)
    : missing ? t("museRegister.missingCredential")
    : t(`museRegister.poolState.${state}`);
  return (
    <span className={`inline-flex shrink-0 items-center gap-1.5 whitespace-nowrap rounded-full px-2 py-1 text-xs font-medium leading-4 ${tone ?? "bg-muted text-muted-foreground"}`}>
      <span className="size-1.5 rounded-full bg-current" />{label}
    </span>
  );
}
