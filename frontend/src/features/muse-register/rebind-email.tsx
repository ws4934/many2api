import { RefreshCw } from "lucide-react";
import { useTranslation } from "react-i18next";

import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Switch } from "@/components/ui/switch";
import { Spinner } from "@/components/ui/spinner";
import { ICloudAliasSync } from "./icloud-alias-sync";
import type { useOmniMailDomains, RebindProvider } from "./muse-register-api";

type ProviderProps = { id: string; value: RebindProvider; onChange: (value: RebindProvider) => void };

// "icloud" selects an OmniMail address type, not an independent OTP provider.
export function RebindMethod({ id, value, onChange }: ProviderProps) {
  const { t } = useTranslation();
  return (
    <Select value={value === "manual" ? "manual" : "omnimail"} onValueChange={onChange}>
      <SelectTrigger id={id}><SelectValue /></SelectTrigger>
      <SelectContent>
        <SelectItem value="manual">{t("museRegister.providers.manual")}</SelectItem>
        <SelectItem value="omnimail">{t("museRegister.omniAuto")}</SelectItem>
      </SelectContent>
    </Select>
  );
}

export function OmniMailAddressType({ id, value, onChange }: ProviderProps) {
  const { t } = useTranslation();
  return (
    <Select value={value} onValueChange={onChange}>
      <SelectTrigger id={id}><SelectValue /></SelectTrigger>
      <SelectContent>
        <SelectItem value="omnimail">{t("museRegister.domainAddress")}</SelectItem>
        <SelectItem value="icloud">{t("museRegister.forwardedAlias")}</SelectItem>
      </SelectContent>
    </Select>
  );
}

type DomainQuery = ReturnType<typeof useOmniMailDomains>;

export function OmniMailDomainSelect({ id, value, onChange, query }: {
  id: string; value: string; onChange: (value: string) => void; query: DomainQuery;
}) {
  const { t } = useTranslation();
  const domains = query.data?.domains ?? [];
  const unavailable = value && !domains.includes(value);
  return (
    <div className="min-w-0 space-y-1">
      <div className="flex gap-1">
        <Select value={value || "random"} onValueChange={(next) => onChange(next === "random" ? "" : next)}>
          <SelectTrigger id={id} className="min-w-0"><SelectValue /></SelectTrigger>
          <SelectContent className="max-h-64">
            <SelectItem value="random">{t("museRegister.randomDomain")}</SelectItem>
            {unavailable && <SelectItem value={value} disabled>{value}</SelectItem>}
            {domains.map((domain) => <SelectItem key={domain} value={domain}>{domain}</SelectItem>)}
          </SelectContent>
        </Select>
        <Button type="button" size="icon" variant="ghost" className="shrink-0" disabled={query.isFetching}
          aria-label={t("museRegister.refreshDomains")} onClick={() => void query.refetch()}>
          {query.isFetching ? <Spinner /> : <RefreshCw />}
        </Button>
      </div>
      {query.isError ? <p role="alert" className="text-xs text-destructive">{query.error.message}</p>
        : query.data && (!domains.length || unavailable) ? <p role="alert" className="text-xs text-destructive">
          {t(!domains.length ? "museRegister.noDomains" : "museRegister.domainUnavailable")}
        </p> : null}
    </div>
  );
}

export type RebindDraft = { deleteOld?: boolean; provider?: RebindProvider; domain?: string; email: string; mailbox: string; country: string };

export function RebindEmailFields({ draft, domains, onChange }: {
  draft: RebindDraft & { provider: RebindProvider; domain: string };
  domains: DomainQuery;
  onChange: (next: RebindDraft) => void;
}) {
  const { t } = useTranslation();
  const { provider, email, mailbox, country } = draft;
  const forwarded = provider === "icloud";
  function changeProvider(next: RebindProvider) {
    if (next !== provider) onChange({ provider: next, email: "", mailbox: "", country, deleteOld: draft.deleteOld });
  }
  return (
    <>
      <div className="space-y-1.5">
        <Label htmlFor="muse-rebind-method">{t("museRegister.rebindMethod")}</Label>
        <RebindMethod id="muse-rebind-method" value={provider} onChange={changeProvider} />
      </div>
      {provider !== "manual" && (
        <div className="space-y-1.5">
          <Label htmlFor="muse-rebind-type">{t("museRegister.omniType")}</Label>
          <OmniMailAddressType id="muse-rebind-type" value={provider} onChange={changeProvider} />
        </div>
      )}
      <div className="space-y-1.5">
        <Label htmlFor="muse-rebind-email">{t(forwarded ? "museRegister.newAlias" : "museRegister.newEmail")}</Label>
        <Input id="muse-rebind-email" value={email} onChange={(event) => onChange({ ...draft, email: event.target.value })}
          placeholder={provider === "manual" ? "name@example.com" : t(forwarded ? "museRegister.aliasPlaceholder" : "museRegister.domainPlaceholder")} />
        {forwarded && <ICloudAliasSync />}
      </div>
      {provider === "omnimail" && !email.trim() ? (
        <div className="min-w-0 space-y-1.5">
          <Label htmlFor="muse-rebind-domain">{t("museRegister.newDomain")}</Label>
          <OmniMailDomainSelect id="muse-rebind-domain" value={draft.domain} query={domains}
            onChange={(domain) => onChange({ ...draft, domain })} />
        </div>
      ) : provider !== "manual" && (
        <div className="space-y-1.5">
          <Label htmlFor="muse-rebind-mailbox">{t(forwarded ? "museRegister.forwardTarget" : "museRegister.mailbox")}</Label>
          <Input id="muse-rebind-mailbox" value={mailbox} onChange={(event) => onChange({ ...draft, mailbox: event.target.value })}
            placeholder={t(forwarded ? "museRegister.forwardPlaceholder" : "museRegister.mailboxPlaceholder")} />
        </div>
      )}
      <div className="space-y-1.5">
        <Label htmlFor="muse-rebind-country">{t("museRegister.country")}</Label>
        <Input id="muse-rebind-country" value={country} onChange={(event) => onChange({ ...draft, country: event.target.value })} placeholder="SG" />
      </div>
      <div className="flex items-start gap-3 rounded-lg border border-border/70 px-3 py-2.5 sm:col-span-2">
        <Switch id="muse-keep-old" checked={!draft.deleteOld} onCheckedChange={(keep) => onChange({ ...draft, deleteOld: !keep })} />
        <div className="space-y-1">
          <Label htmlFor="muse-keep-old">{t("museRegister.keepOld")}</Label>
          <p className={draft.deleteOld ? "text-xs text-destructive" : "text-xs text-muted-foreground"}>
            {t(draft.deleteOld ? "museRegister.removeOldHelp" : "museRegister.keepOldHelp")}
          </p>
        </div>
      </div>
    </>
  );
}
