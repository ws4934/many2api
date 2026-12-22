import { ArrowUpRight, Check, Globe, Monitor } from "lucide-react";
import type { ReactNode } from "react";
import { Controller, useWatch, type UseFormReturn } from "react-hook-form";
import { useTranslation } from "react-i18next";
import { Link } from "react-router-dom";

import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { useOmniMailDomains } from "@/features/muse-register/muse-register-api";
import { OmniMailAddressType, OmniMailDomainSelect, RebindMethod } from "@/features/muse-register/rebind-email";
import { Textarea } from "@/components/ui/textarea";
import { testMuseBrowser, type MuseRuntime } from "./settings-api";
import { DurationInput, ServiceTestButton, SettingsField, SettingsSection, SettingsSwitch } from "./settings-fields";
import type { SettingsForm } from "./settings-model";

type Form = UseFormReturn<SettingsForm>;
const defaultBrowserURL = "http://muse-browser:9222";

const modes = [
  { mode: "protocol", browser: false, icon: Globe, label: "settingsMuse.protocol" },
  { mode: "browser", browser: true, icon: Monitor, label: "settingsMuse.browser" },
] as const;

type ConnectionProps = { form: Form; runtime?: MuseRuntime; activeURL?: string };

function ConnectionSettings({ form, runtime, activeURL }: ConnectionProps) {
  const { t } = useTranslation();
  const [useBrowser, address, pages] = useWatch({ control: form.control, name: ["providerMuse.useBrowser", "providerMuse.browserURL", "providerMuse.maxPages"] });
  const errors = form.formState.errors.providerMuse;
  const dirty = form.formState.dirtyFields.providerMuse;
  const activeBrowser = runtime?.mode === "browser" ? runtime : undefined;
  return (
    <SettingsSection title={t("settingsMuse.connection")} action={
      <Button asChild variant="ghost" className="-mr-2 gap-1 px-2 text-muted-foreground">
        <Link to="/accounts?provider=muse">{t("accounts.title")}<ArrowUpRight /></Link>
      </Button>
    }>
      <Controller control={form.control} name="providerMuse.useBrowser" render={({ field }) => (
        <fieldset className="grid min-w-0 gap-3 py-4 @sm:grid-cols-2">
          <legend className="sr-only">{t("settingsMuse.connection")}</legend>
          {modes.map(({ mode, browser, icon: Icon, label }) => (
            <label key={label} className="flex cursor-pointer items-center gap-3 rounded-lg border p-3 transition-colors hover:bg-muted/50 has-checked:border-teal-600/60 has-checked:bg-teal-500/5 has-checked:text-teal-800 has-focus-visible:ring-2 dark:has-checked:text-teal-300">
              <input className="peer sr-only" name={field.name} type="radio" value={String(browser)}
                checked={field.value === browser} onBlur={field.onBlur} onChange={() => field.onChange(browser)} />
              <Icon aria-hidden className="size-5 shrink-0" />
              <span className="flex flex-1 flex-wrap items-center gap-2 text-sm font-medium">
                {t(label)}
                {runtime?.mode === mode ? (
                  <span className="rounded bg-teal-500/10 px-1.5 py-0.5 text-xs text-teal-800 dark:text-teal-300">{t("settingsMuse.active")}</span>
                ) : runtime && field.value === browser && (
                  <span className="rounded bg-amber-500/10 px-1.5 py-0.5 text-xs text-amber-800 dark:text-amber-300">{t("settingsMuse.pending")}</span>
                )}
              </span>
              <span className="flex size-4 shrink-0 items-center justify-center rounded-full border peer-checked:border-teal-600 peer-checked:bg-teal-600">
                {field.value === browser && <Check className="size-3 text-white" strokeWidth={3} />}
              </span>
            </label>
          ))}
        </fieldset>
      )} />
      {(useBrowser || dirty?.browserURL || dirty?.maxPages || errors?.browserURL || errors?.maxPages) && (
        <div className="border-t">
          <SettingsField controlId="muse-browser-url" label={t("settingsMuse.browserURL")} error={errors?.browserURL}
            description={activeBrowser && activeURL !== address ? t("settingsMuse.current", { value: activeURL || defaultBrowserURL }) : undefined}>
            <div className="flex min-w-0 gap-2">
              <Input id="muse-browser-url" type="url" className="min-w-0" placeholder={defaultBrowserURL} {...form.register("providerMuse.browserURL")} />
              <ServiceTestButton address={address} test={testMuseBrowser} label={t("settingsMuse.testBrowser")} passedKey="settingsMuse.browserTestPassed" />
            </div>
          </SettingsField>
          <SettingsField controlId="muse-max-pages" label={t("settingsMuse.maxPages")} error={errors?.maxPages}
            badge={activeBrowser && activeBrowser.maxPages !== pages ? t("settingsMuse.current", { value: activeBrowser.maxPages }) : undefined}>
            <Input id="muse-max-pages" type="number" min={1} max={16} {...form.register("providerMuse.maxPages", { valueAsNumber: true })} />
          </SettingsField>
        </div>
      )}
    </SettingsSection>
  );
}

export function MuseSettings({ form, runtime, activeURL, children }: ConnectionProps & { children: ReactNode }) {
  const { t } = useTranslation();
  const regErrors = form.formState.errors.providerMuse?.registration;
  const defaultProvider = useWatch({ control: form.control, name: "providerMuse.registration.emailProvider" });
  const domains = useOmniMailDomains(defaultProvider === "omnimail");
  return (
    <>
      <ConnectionSettings form={form} runtime={runtime} activeURL={activeURL} />
      {children}
      <SettingsSection title={t("settingsMuse.registrationTitle")}>
        <Controller control={form.control} name="providerMuse.registration.emailProvider" render={({ field }) => (
          <>
            <SettingsField controlId="muse-reg-email-provider" label={t("settingsMuse.emailProvider")} description={t("settingsMuse.emailProviderHelp")} error={regErrors?.emailProvider}>
              <RebindMethod id="muse-reg-email-provider" value={field.value} onChange={field.onChange} />
            </SettingsField>
            {field.value !== "manual" && (
              <SettingsField controlId="muse-reg-address-type" label={t("museRegister.omniType")}>
                <OmniMailAddressType id="muse-reg-address-type" value={field.value} onChange={field.onChange} />
              </SettingsField>
            )}
          </>
        )} />
        {defaultProvider === "omnimail" && (
          <SettingsField controlId="muse-reg-omnimail-domain" label={t("settingsMuse.omnimailDomain")} description={t("settingsMuse.omnimailDomainHelp")} error={regErrors?.omnimailDomain}>
            <Controller control={form.control} name="providerMuse.registration.omnimailDomain" render={({ field }) => (
              <OmniMailDomainSelect id="muse-reg-omnimail-domain" value={field.value || ""} onChange={field.onChange} query={domains} />
            )} />
          </SettingsField>
        )}
        <SettingsField controlId="muse-reg-icloud-forward" label={t("settingsMuse.icloudForwardMailbox")} description={t("settingsMuse.icloudForwardMailboxHelp")} error={regErrors?.icloudForwardMailbox}><Input id="muse-reg-icloud-forward" placeholder="mailbox@example.com" {...form.register("providerMuse.registration.icloudForwardMailbox")} /></SettingsField>
        <SettingsField controlId="muse-reg-icloud-account" label={t("settingsMuse.icloudAccountID")} description={t("settingsMuse.icloudAccountIDHelp")} error={regErrors?.icloudAccountID}><Input id="muse-reg-icloud-account" {...form.register("providerMuse.registration.icloudAccountID")} /></SettingsField>
        <SettingsField controlId="muse-reg-invite-codes" label={t("settingsMuse.inviteCodes")} description={t("settingsMuse.inviteCodesHelp")} error={regErrors?.inviteCodes}><Textarea id="muse-reg-invite-codes" rows={3} placeholder={"0NOSWJ\nABC123"} {...form.register("providerMuse.registration.inviteCodes")} /></SettingsField>
        <SettingsField controlId="muse-reg-lang" label={t("settingsMuse.defaultLang")} error={regErrors?.defaultLang}><Input id="muse-reg-lang" placeholder="en-SG" {...form.register("providerMuse.registration.defaultLang")} /></SettingsField>
        <SettingsField controlId="muse-reg-region" label={t("settingsMuse.defaultRegion")} error={regErrors?.defaultRegion}><Input id="muse-reg-region" placeholder="SG" {...form.register("providerMuse.registration.defaultRegion")} /></SettingsField>
        <SettingsField controlId="muse-reg-otp-timeout" label={t("settingsMuse.otpTimeout")} error={regErrors?.otpTimeout}><Controller control={form.control} name="providerMuse.registration.otpTimeout" render={({ field }) => <DurationInput id="muse-reg-otp-timeout" value={field.value} onChange={field.onChange} />} /></SettingsField>
        <SettingsField controlId="muse-reg-session-ttl" label={t("settingsMuse.sessionTTL")} error={regErrors?.sessionTTL}><Controller control={form.control} name="providerMuse.registration.sessionTTL" render={({ field }) => <DurationInput id="muse-reg-session-ttl" value={field.value} onChange={field.onChange} />} /></SettingsField>
        <SettingsField controlId="muse-reg-max-concurrent" label={t("settingsMuse.maxConcurrent")} description={t("settingsMuse.maxConcurrentHelp")} error={regErrors?.maxConcurrent}><Input id="muse-reg-max-concurrent" type="number" min={0} max={16} {...form.register("providerMuse.registration.maxConcurrent", { valueAsNumber: true })} /></SettingsField>
        <SettingsField controlId="muse-reg-batch-max" label={t("settingsMuse.batchMaxEmails")} description={t("settingsMuse.batchMaxEmailsHelp")} error={regErrors?.batchMaxEmails}><Input id="muse-reg-batch-max" type="number" min={0} max={200} {...form.register("providerMuse.registration.batchMaxEmails", { valueAsNumber: true })} /></SettingsField>
      </SettingsSection>
      <SettingsSection title={t("settingsMuse.telemetryTitle")} action={
        <Button asChild variant="ghost" className="-mr-2 gap-1 px-2 text-muted-foreground">
          <Link to="/system-logs?provider=muse&search=muse_telemetry">{t("settingsMuse.telemetryLogs")}<ArrowUpRight /></Link>
        </Button>
      }>
        <p className="pt-4 text-[13px] leading-5 text-muted-foreground">{t("settingsMuse.telemetryHelp")}</p>
        <SettingsSwitch control={form.control} name="providerMuse.registration.falcoEnabled" controlId="muse-reg-falco" label={t("settingsMuse.falcoEnabled")} description={t("settingsMuse.falcoEnabledHelp")} />
        <SettingsSwitch control={form.control} name="providerMuse.registration.caaEnabled" controlId="muse-reg-caa" label={t("settingsMuse.caaEnabled")} description={t("settingsMuse.caaEnabledHelp")} />
      </SettingsSection>
    </>
  );
}
