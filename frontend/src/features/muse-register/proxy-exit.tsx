import { useTranslation } from "react-i18next";

export function ProxyExit({ exitIp, country }: { exitIp: string; country?: string }) {
  const { t, i18n } = useTranslation();
  const region = country && /^[A-Z]{2}$/.test(country)
    ? new Intl.DisplayNames([i18n.language], { type: "region" }).of(country)
    : undefined;
  return (
    <span className="flex flex-wrap items-baseline gap-x-2 text-xs leading-5">
      <span className="text-muted-foreground">{t("museRegister.startup.exit")}</span>
      <bdi className="font-mono break-all text-foreground select-all">{exitIp}</bdi>
      {country && <span className="text-foreground">{region && region !== country && region + " · "}{country}</span>}
    </span>
  );
}
