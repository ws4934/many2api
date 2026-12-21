import { Check, RotateCcw, Sparkles } from "lucide-react";
import { useState } from "react";
import { Controller } from "react-hook-form";
import { useTranslation } from "react-i18next";
import { Navigate, useBeforeUnload, useBlocker, useSearchParams } from "react-router-dom";

import { AlertDialog, AlertDialogAction, AlertDialogCancel, AlertDialogContent, AlertDialogDescription, AlertDialogFooter, AlertDialogHeader, AlertDialogTitle } from "@/components/ui/alert-dialog";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Spinner } from "@/components/ui/spinner";
import { Switch } from "@/components/ui/switch";
import { Tabs, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { Textarea } from "@/components/ui/textarea";
import { EgressNodes } from "@/features/settings/egress-nodes";
import { testAdobeMint } from "@/features/settings/settings-api";
import { VersionUpdateSection } from "@/features/system/version-update";
import { Tooltip, TooltipContent, TooltipTrigger } from "@/components/ui/tooltip";
import { UNLIMITED_ROUTING_ATTEMPTS } from "@/features/settings/settings-model";
import { useSettings } from "@/features/settings/use-settings";
import { ErrorState } from "@/shared/components/data-state";
import { formatCompactDateTime, formatDateTime } from "@/shared/lib/format";
import { MuseAccess } from "./muse-access";
import { MuseSettings } from "./muse-settings";
import { AttemptsInput, ByteSizeInput, DurationInput, ServiceTestButton, SettingsField, SettingsSection, SettingsSwitch } from "./settings-fields";
import { SettingsNavigation, SettingsPane } from "./settings-navigation";

const cleanupPrompts = {
  autoCleanReauthEnabled: { title: "settings.accounts.autoCleanEnableTitle", description: "settings.accounts.autoCleanEnableDescription" },
  autoCleanIncludeDisabled: { title: "settings.accounts.autoCleanIncludeDisabledTitle", description: "settings.accounts.autoCleanIncludeDisabledDescription" },
  autoDeleteConsoleUnlinked: { title: "settings.accounts.autoDeleteConsoleUnlinked", description: "settings.accounts.autoDeleteConsoleUnlinkedHelp" },
} as const;

export function SettingsPage() {
  const [params] = useSearchParams();
  if (params.get("tab") === "credentials") return <Navigate replace to="/settings?tab=muse" />;
  return <GlobalSettings />;
}

function GlobalSettings() {
  const { t, i18n } = useTranslation();
  const { form, snapshot, settingsQuery, reset, save, saving, stale, acceptSnapshot } = useSettings();
  const [autoCleanConfirm, setAutoCleanConfirm] = useState<keyof typeof cleanupPrompts | null>(null);
  const [unlimitedAttemptsConfirm, setUnlimitedAttemptsConfirm] = useState(false);
  // The egress pool loads only once its tab is opened (panes are force-mounted).
  const [egressOpened, setEgressOpened] = useState(false);
  const autoCleanEnabled = form.watch("accounts.autoCleanReauthEnabled") === true;
  const buildForbiddenReauthEnabled = form.watch("accounts.markBuildForbiddenReauth") === true;
  const segmentedSelectorEnabled = form.watch("routing.segmentedSelector.enabled") === true;
  const { isDirty, errors, dirtyFields, submitCount } = form.formState;
  const blocker = useBlocker(({ currentLocation, nextLocation }) =>
    isDirty && currentLocation.pathname !== nextLocation.pathname && nextLocation.pathname !== "/login");
  useBeforeUnload((event) => {
    if (isDirty) event.preventDefault();
  });

  if (!snapshot && settingsQuery.isError) {
    return <ErrorState message={settingsQuery.error.message} onRetry={() => void settingsQuery.refetch()} />;
  }

  const latest = settingsQuery.data;
  const draftClearanceMode = form.watch("providerWeb.clearanceMode");
  const activeClearanceMode = latest?.config.providerWeb.clearanceMode ?? draftClearanceMode;
  const buildClientVersion = form.watch("providerBuild.clientVersion");
  const buildUserAgent = form.watch("providerBuild.userAgent");
  const recommendedBuild = snapshot?.recommendedProviderBuild;
  const recommendedBuildApplied = recommendedBuild != null
    && buildClientVersion === recommendedBuild.clientVersion
    && buildUserAgent === recommendedBuild.userAgent;
  const syncRecommendedBuild = () => {
    if (!recommendedBuild) return;
    form.setValue("providerBuild.clientVersion", recommendedBuild.clientVersion, { shouldDirty: true, shouldTouch: true, shouldValidate: true });
    form.setValue("providerBuild.userAgent", recommendedBuild.userAgent, { shouldDirty: true, shouldTouch: true, shouldValidate: true });
  };

  return (
    <form noValidate className="w-full" onSubmit={form.handleSubmit(save)}>
      <header className="sticky top-12 z-30 flex h-16 items-center justify-between gap-3 border-b bg-background lg:top-0 lg:h-[72px]">
        <div className="min-w-0">
          <h1 className="text-xl font-semibold tracking-tight">{t("settings.title")}</h1>
          <p role="status" className="mt-0.5 truncate text-xs text-muted-foreground">
            {isDirty ? (
              <span className="inline-flex items-center gap-1.5 text-amber-700 dark:text-amber-400">
                <span className="size-1.5 rounded-full bg-current" />{t("settings.unsaved")}
              </span>
            ) : latest?.restartRequired.length ? t("settings.savedRestart")
              : snapshot && snapshot.revision !== "0"
              ? <time dateTime={snapshot.updatedAt}>
                  <span className="sm:hidden">{formatCompactDateTime(snapshot.updatedAt, i18n.language)}</span>
                  <span className="hidden sm:inline">{t("settings.updatedAt", { time: formatDateTime(snapshot.updatedAt, i18n.language) })}</span>
                </time>
              : null}
          </p>
        </div>
        <div className="flex shrink-0 items-center gap-2">
          <Tooltip>
            <TooltipTrigger asChild>
              <Button type="button" variant="ghost" size="icon" aria-label={t("settings.resetAll")} disabled={saving || !isDirty} onClick={reset}>
                <RotateCcw />
              </Button>
            </TooltipTrigger>
            <TooltipContent>{t("settings.resetAll")}</TooltipContent>
          </Tooltip>
          <Button type="submit" className="h-9 px-4 text-[13px]" disabled={saving || !isDirty || stale}>
            {saving ? <Spinner /> : <Check />}
            <span className="sm:hidden">{t("common.save")}</span>
            <span className="hidden sm:inline">{t("settings.saveAll")}</span>
          </Button>
        </div>
      </header>
      <AlertDialog open={blocker.state === "blocked"} onOpenChange={(open) => { if (!open) blocker.reset?.(); }}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>{t("settings.discardTitle")}</AlertDialogTitle>
            <AlertDialogDescription>{t("settings.unsaved")}</AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>{t("common.cancel")}</AlertDialogCancel>
            <Button type="button" onClick={() => blocker.proceed?.()}>{t("settings.discard")}</Button>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
      {settingsQuery.isError && (
        <div role="alert" className="mt-4 flex items-center gap-2 text-sm text-destructive">
          {t("settings.refreshFailed")}
          <Button type="button" variant="outline" onClick={() => void settingsQuery.refetch()}>{t("common.retry")}</Button>
        </div>
      )}
      {stale && (
        <div role="alert" className="mt-4 flex flex-wrap items-center justify-between gap-2 rounded-lg bg-amber-500/10 px-4 py-2 text-sm text-amber-800 dark:text-amber-300">
          {t("settings.stale")}
          <Button type="button" variant="outline" onClick={reset}>{t("settings.loadLatest")}</Button>
        </div>
      )}
      {!snapshot ? <div className="flex min-h-64 items-center justify-center"><Spinner /></div> : (
        <SettingsNavigation saving={saving} errors={errors} dirtyFields={dirtyFields} submitCount={submitCount} onDelivery={setEgressOpened}>
          <SettingsPane value="build">
            <SettingsSection
              title={t("models.providerGrokBuild")}
              action={recommendedBuild && !recommendedBuildApplied ? (
                <Tooltip>
                  <TooltipTrigger asChild>
                    <Button type="button" variant="secondary" size="sm" disabled={saving} onClick={syncRecommendedBuild}>
                      <Sparkles />{t("settings.provider.syncRecommendedVersion")}
                    </Button>
                  </TooltipTrigger>
                  <TooltipContent>{t("settings.provider.syncRecommendedVersionDescription")}</TooltipContent>
                </Tooltip>
              ) : undefined}
            >
              <SettingsField controlId="provider-base-url" label={t("settings.provider.baseURL")} description={t("settings.provider.baseURLHelp")} error={errors.providerBuild?.baseURL}><Input id="provider-base-url" {...form.register("providerBuild.baseURL")} /></SettingsField>
              <SettingsField controlId="provider-fallback-base-url" label={t("settings.provider.fallbackBaseURL")} description={t("settings.provider.fallbackBaseURLHelp")} error={errors.providerBuild?.fallbackBaseURL}><Input id="provider-fallback-base-url" {...form.register("providerBuild.fallbackBaseURL")} /></SettingsField>
              <SettingsField controlId="provider-client-version" label={t("settings.provider.clientVersion")} description={t("settings.provider.clientVersionHelp")} badge={recommendedBuild ? t("settings.provider.recommendedVersion", { version: recommendedBuild.clientVersion }) : undefined} error={errors.providerBuild?.clientVersion}><Input id="provider-client-version" {...form.register("providerBuild.clientVersion")} /></SettingsField>
              <SettingsField controlId="provider-client-identifier" label={t("settings.provider.clientIdentifier")} description={t("settings.provider.clientIdentifierHelp")} error={errors.providerBuild?.clientIdentifier}><Input id="provider-client-identifier" {...form.register("providerBuild.clientIdentifier")} /></SettingsField>
              <SettingsField controlId="provider-token-auth" label={t("settings.provider.tokenAuth")} description={t("settings.provider.tokenAuthHelp")} error={errors.providerBuild?.tokenAuth}><Input id="provider-token-auth" autoComplete="off" {...form.register("providerBuild.tokenAuth")} /></SettingsField>
              <SettingsField controlId="provider-user-agent" label={t("settings.provider.userAgent")} description={t("settings.provider.userAgentHelp")} error={errors.providerBuild?.userAgent}><Input id="provider-user-agent" {...form.register("providerBuild.userAgent")} /></SettingsField>
              <SettingsField controlId="provider-response-header-timeout" label={t("settingsBuildTransport.responseHeaderTimeout")} description={t("settingsBuildTransport.responseHeaderTimeoutHelp")} error={errors.providerBuild?.responseHeaderTimeout}><Controller control={form.control} name="providerBuild.responseHeaderTimeout" render={({ field }) => <DurationInput id="provider-response-header-timeout" value={field.value} onChange={field.onChange} />} /></SettingsField>
              <SettingsField controlId="provider-stream-idle-timeout" label={t("settingsBuildTransport.streamIdleTimeout")} description={t("settingsBuildTransport.streamIdleTimeoutHelp")} error={errors.providerBuild?.streamIdleTimeout}><Controller control={form.control} name="providerBuild.streamIdleTimeout" render={({ field }) => <DurationInput id="provider-stream-idle-timeout" value={field.value} onChange={field.onChange} />} /></SettingsField>
            </SettingsSection>
          </SettingsPane>

          <SettingsPane value="web">
            <SettingsSection title={t("settings.web.title")}>
              <SettingsField controlId="web-base-url" label={t("settings.web.baseURL")} description={t("settings.web.baseURLHelp")} error={errors.providerWeb?.baseURL}><Input id="web-base-url" {...form.register("providerWeb.baseURL")} /></SettingsField>
              <SettingsField controlId="web-quota-timeout" label={t("settings.web.quotaTimeout")} description={t("settings.web.quotaTimeoutHelp")} error={errors.providerWeb?.quotaTimeout}><Controller control={form.control} name="providerWeb.quotaTimeout" render={({ field }) => <DurationInput id="web-quota-timeout" value={field.value} onChange={field.onChange} />} /></SettingsField>
              <SettingsField controlId="web-chat-timeout" label={t("settings.web.chatTimeout")} description={t("settings.web.chatTimeoutHelp")} error={errors.providerWeb?.chatTimeout}><Controller control={form.control} name="providerWeb.chatTimeout" render={({ field }) => <DurationInput id="web-chat-timeout" value={field.value} onChange={field.onChange} />} /></SettingsField>
              <SettingsField controlId="web-stream-idle-timeout" label={t("settings.web.streamIdleTimeout")} description={t("settings.web.streamIdleTimeoutHelp")} error={errors.providerWeb?.streamIdleTimeout}><Controller control={form.control} name="providerWeb.streamIdleTimeout" render={({ field }) => <DurationInput id="web-stream-idle-timeout" value={field.value} onChange={field.onChange} />} /></SettingsField>
              <SettingsField controlId="web-image-timeout" label={t("settings.web.imageTimeout")} description={t("settings.web.imageTimeoutHelp")} error={errors.providerWeb?.imageTimeout}><Controller control={form.control} name="providerWeb.imageTimeout" render={({ field }) => <DurationInput id="web-image-timeout" value={field.value} onChange={field.onChange} />} /></SettingsField>
              <SettingsField controlId="web-video-timeout" label={t("settings.web.videoTimeout")} description={t("settings.web.videoTimeoutHelp")} error={errors.providerWeb?.videoTimeout}><Controller control={form.control} name="providerWeb.videoTimeout" render={({ field }) => <DurationInput id="web-video-timeout" value={field.value} onChange={field.onChange} />} /></SettingsField>
              <SettingsField controlId="web-free-video-duration-cap" label={t("settings.web.freeVideoDurationCap")} description={t("settings.web.freeVideoDurationCapHelp")} error={errors.providerWeb?.freeVideoDurationCap}><Input id="web-free-video-duration-cap" type="number" min={1} max={15} {...form.register("providerWeb.freeVideoDurationCap", { valueAsNumber: true })} /></SettingsField>
              <SettingsField controlId="web-recovery-base" label={t("settings.web.recoveryBackoffBase")} description={t("settings.web.recoveryBackoffBaseHelp")} error={errors.providerWeb?.recoveryBackoffBase}><Controller control={form.control} name="providerWeb.recoveryBackoffBase" render={({ field }) => <DurationInput id="web-recovery-base" value={field.value} onChange={field.onChange} />} /></SettingsField>
              <SettingsField controlId="web-recovery-max" label={t("settings.web.recoveryBackoffMax")} description={t("settings.web.recoveryBackoffMaxHelp")} error={errors.providerWeb?.recoveryBackoffMax}><Controller control={form.control} name="providerWeb.recoveryBackoffMax" render={({ field }) => <DurationInput id="web-recovery-max" value={field.value} onChange={field.onChange} />} /></SettingsField>
              <SettingsSwitch control={form.control} name="providerWeb.allowNSFW" controlId="web-nsfw" label={t("settings.web.allowNSFW")} description={t("settings.web.allowNSFWHelp")} />
            </SettingsSection>
          </SettingsPane>

          <SettingsPane value="console">
            <SettingsSection title={t("console.name")}>
              <SettingsField controlId="console-base-url" label={t("console.baseURL")} description={t("settings.console.baseURLHelp")} error={errors.providerConsole?.baseURL}><Input id="console-base-url" type="url" {...form.register("providerConsole.baseURL")} /></SettingsField>
              <SettingsField controlId="console-chat-timeout" label={t("console.chatTimeout")} description={t("settings.console.chatTimeoutHelp")} error={errors.providerConsole?.chatTimeout}><Controller control={form.control} name="providerConsole.chatTimeout" render={({ field }) => <DurationInput id="console-chat-timeout" value={field.value} onChange={field.onChange} />} /></SettingsField>
              <SettingsField controlId="console-stream-idle-timeout" label={t("settings.console.streamIdleTimeout")} description={t("settings.console.streamIdleTimeoutHelp")} error={errors.providerConsole?.streamIdleTimeout}><Controller control={form.control} name="providerConsole.streamIdleTimeout" render={({ field }) => <DurationInput id="console-stream-idle-timeout" value={field.value} onChange={field.onChange} />} /></SettingsField>
            </SettingsSection>
          </SettingsPane>

          <SettingsPane value="chatgpt">
            <SettingsSection title={t("settingsChatGPT.title")}>
              <SettingsField controlId="chatgpt-image-conversation-model" label={t("settingsChatGPT.imageConversationModel")} description={t("settingsChatGPT.imageConversationModelHelp")} error={errors.providerChatGPT?.imageConversationModel}><Input id="chatgpt-image-conversation-model" {...form.register("providerChatGPT.imageConversationModel")} /></SettingsField>
              <SettingsField controlId="chatgpt-default-image-model" label={t("settingsChatGPT.defaultImageModel")} description={t("settingsChatGPT.defaultImageModelHelp")} error={errors.providerChatGPT?.defaultImageModel}><Input id="chatgpt-default-image-model" {...form.register("providerChatGPT.defaultImageModel")} /></SettingsField>
              <SettingsField controlId="chatgpt-output-token-limit" label={t("settingsChatGPT.outputTokenLimit")} description={t("settingsChatGPT.outputTokenLimitHelp")} error={errors.providerChatGPT?.outputTokenLimit}><Input id="chatgpt-output-token-limit" type="number" min={1} max={131_072} {...form.register("providerChatGPT.outputTokenLimit", { valueAsNumber: true })} /></SettingsField>
              <SettingsField controlId="chatgpt-vision-tokens" label={t("settingsChatGPT.visionTokens")} description={t("settingsChatGPT.visionTokensHelp")} error={errors.providerChatGPT?.visionTokens}><Input id="chatgpt-vision-tokens" type="number" min={0} max={100_000} {...form.register("providerChatGPT.visionTokens", { valueAsNumber: true })} /></SettingsField>
              <SettingsSwitch control={form.control} name="providerChatGPT.cloudflareClearance" controlId="chatgpt-cloudflare-clearance" label={t("settingsChatGPT.cloudflareClearance")} description={t("settingsChatGPT.cloudflareClearanceHelp")} />
            </SettingsSection>
          </SettingsPane>

          <SettingsPane value="adobe">
            <SettingsSection title={t("settingsAdobe.title")}>
              <SettingsField controlId="adobe-sherlock-mint-api" label={t("settingsAdobe.sherlockMintAPI")} description={t("settingsAdobe.sherlockMintAPIHelp")} error={errors.providerAdobe?.sherlockMintAPI}><div className="flex min-w-0 gap-2"><Input id="adobe-sherlock-mint-api" type="url" className="min-w-0" placeholder="http://mint:8777" {...form.register("providerAdobe.sherlockMintAPI")} /><ServiceTestButton address={form.watch("providerAdobe.sherlockMintAPI")} test={testAdobeMint} label={t("settingsAdobe.testMint")} passedKey="settingsAdobe.mintTestPassed" /></div></SettingsField>
              <SettingsField controlId="adobe-timeout" label={t("settingsAdobe.timeout")} description={t("settingsAdobe.timeoutHelp")} error={errors.providerAdobe?.timeout}><Controller control={form.control} name="providerAdobe.timeout" render={({ field }) => <DurationInput id="adobe-timeout" value={field.value} onChange={field.onChange} />} /></SettingsField>
            </SettingsSection>
          </SettingsPane>

          <SettingsPane value="muse" lazy>
            <MuseSettings form={form} runtime={settingsQuery.isError ? undefined : latest?.museRuntime} activeURL={latest?.config.providerMuse.browserURL}>
              <MuseAccess snapshot={latest ?? snapshot} onSaved={acceptSnapshot} />
            </MuseSettings>
          </SettingsPane>

          <SettingsPane value="delivery">
            <SettingsSection title={t("settings.media.jobsTitle")}>
              <SettingsField controlId="media-max-image-count" label={t("settings.media.maxImageCount")} description={t("settings.media.maxImageCountHelp")} error={errors.media?.maxImageCount}>
                <Input id="media-max-image-count" type="number" min={1} max={10} {...form.register("media.maxImageCount", { valueAsNumber: true })} />
              </SettingsField>
              {/* This legacy Web setting controls all providers' media workers. */}
              <SettingsField controlId="media-job-concurrency" label={t("settings.media.jobConcurrency")} description={t("settings.media.jobConcurrencyHelp")} badge={t("settings.restartRequired")} error={errors.providerWeb?.mediaConcurrency}><Input id="media-job-concurrency" type="number" min={1} max={256} {...form.register("providerWeb.mediaConcurrency", { valueAsNumber: true })} /></SettingsField>
            </SettingsSection>
            <SettingsSection title={t("settings.media.title")}>
              <SettingsField controlId="media-max-image-size" label={t("settings.media.maxImageSize")} description={t("settings.media.maxImageSizeHelp")} error={errors.media?.maxImageSize}>
                <Controller control={form.control} name="media.maxImageSize" render={({ field }) => <ByteSizeInput id="media-max-image-size" value={field.value} onChange={field.onChange} />} />
              </SettingsField>
              <SettingsField controlId="media-max-total-size" label={t("settings.media.maxTotalSize")} description={t("settings.media.maxTotalSizeHelp")} error={errors.media?.maxTotalSize}>
                <Controller control={form.control} name="media.maxTotalSize" render={({ field }) => <ByteSizeInput id="media-max-total-size" value={field.value} onChange={field.onChange} />} />
              </SettingsField>
              <SettingsField controlId="media-cleanup-threshold" label={t("settings.media.cleanupThresholdPercent")} description={t("settings.media.cleanupThresholdPercentHelp")} error={errors.media?.cleanupThresholdPercent}>
                <div className="flex min-w-0">
                  <Input id="media-cleanup-threshold" type="number" min={50} max={95} className="min-w-0 rounded-r-none" {...form.register("media.cleanupThresholdPercent", { valueAsNumber: true })} />
                  <div className="flex h-8 w-24 shrink-0 items-center justify-start rounded-r-md bg-secondary/55 px-3 text-xs text-foreground">%</div>
                </div>
              </SettingsField>
              <SettingsField controlId="media-cleanup-interval" label={t("settings.media.cleanupInterval")} description={t("settings.media.cleanupIntervalHelp")} error={errors.media?.cleanupInterval}>
                <Controller control={form.control} name="media.cleanupInterval" render={({ field }) => <DurationInput id="media-cleanup-interval" value={field.value} onChange={field.onChange} />} />
              </SettingsField>
              <SettingsField controlId="frontend-public-api-base-url" label={t("settings.media.publicApiBaseURL")} description={t("settings.media.publicApiBaseURLHelp")} error={errors.frontend?.publicApiBaseURL}>
                <Input id="frontend-public-api-base-url" placeholder="https://api.example.com" {...form.register("frontend.publicApiBaseURL")} />
              </SettingsField>
            </SettingsSection>

            <SettingsSection title={t("settings.egress.clearance")}>
              <SettingsField controlId="egress-clearance-mode" label={t("settings.web.clearanceMode")} description={t("settings.web.clearanceModeHelp")} error={errors.providerWeb?.clearanceMode}>
                <Controller control={form.control} name="providerWeb.clearanceMode" render={({ field }) => (
                  <Tabs value={field.value ?? "manual"} onValueChange={field.onChange}>
                    <TabsList id="egress-clearance-mode" className="grid w-full grid-cols-3 bg-muted/55">
                      <TabsTrigger value="manual" className="px-1 font-normal">{t("settings.web.clearanceManual")}</TabsTrigger>
                      <TabsTrigger value="flaresolverr" className="px-1 font-normal">{t("settings.web.clearanceFlareSolverr")}</TabsTrigger>
                      <TabsTrigger value="on_demand" className="px-1 font-normal">{t("settings.web.clearanceOnDemand")}</TabsTrigger>
                    </TabsList>
                  </Tabs>
                )} />
              </SettingsField>
              {draftClearanceMode !== "manual" || errors.providerWeb?.clearanceTimeout || errors.providerWeb?.clearanceRefresh || errors.providerWeb?.flareSolverrURL ? <>
                <SettingsField controlId="egress-flaresolverr-url" label={t("settings.web.flareSolverrURL")} description={t("settings.web.flareSolverrURLHelp")} error={errors.providerWeb?.flareSolverrURL}><Input id="egress-flaresolverr-url" type="url" placeholder="http://flaresolverr:8191" {...form.register("providerWeb.flareSolverrURL")} /></SettingsField>
                <SettingsField controlId="egress-clearance-timeout" label={t("settings.web.clearanceTimeout")} description={t("settings.web.clearanceTimeoutHelp")} error={errors.providerWeb?.clearanceTimeout}><Controller control={form.control} name="providerWeb.clearanceTimeout" render={({ field }) => <DurationInput id="egress-clearance-timeout" value={field.value} onChange={field.onChange} />} /></SettingsField>
                {draftClearanceMode === "flaresolverr" || errors.providerWeb?.clearanceRefresh ? <SettingsField controlId="egress-clearance-refresh" label={t("settings.web.clearanceRefresh")} description={t("settings.web.clearanceRefreshHelp")} error={errors.providerWeb?.clearanceRefresh}><Controller control={form.control} name="providerWeb.clearanceRefresh" render={({ field }) => <DurationInput id="egress-clearance-refresh" value={field.value} onChange={field.onChange} />} /></SettingsField> : null}
              </> : null}
            </SettingsSection>

            {egressOpened ? <EgressNodes title={t("settings.egress.title")} clearanceMode={activeClearanceMode} /> : null}
          </SettingsPane>

          <SettingsPane value="policies">
            <SettingsSection title={t("settings.server.title")}>
              <SettingsField controlId="server-max-concurrent-requests" label={t("settings.server.maxConcurrentRequests")} description={t("settings.server.maxConcurrentRequestsHelp")} error={errors.server?.maxConcurrentRequests}>
                <Input id="server-max-concurrent-requests" type="number" min={1} max={100_000} {...form.register("server.maxConcurrentRequests", { valueAsNumber: true })} />
              </SettingsField>
            </SettingsSection>

            <SettingsSection title={t("settings.batch.title")}>
              <SettingsField controlId="batch-import-concurrency" label={t("settings.batch.importConcurrency")} description={t("settings.batch.importConcurrencyHelp")} error={errors.batch?.importConcurrency}><Input id="batch-import-concurrency" type="number" min={1} max={50} {...form.register("batch.importConcurrency", { valueAsNumber: true })} /></SettingsField>
              <SettingsField controlId="batch-conversion-concurrency" label={t("settings.batch.conversionConcurrency")} description={t("settings.batch.conversionConcurrencyHelp")} error={errors.batch?.conversionConcurrency}><Input id="batch-conversion-concurrency" type="number" min={1} max={50} {...form.register("batch.conversionConcurrency", { valueAsNumber: true })} /></SettingsField>
              <SettingsField controlId="batch-sync-concurrency" label={t("settings.batch.syncConcurrency")} description={t("settings.batch.syncConcurrencyHelp")} error={errors.batch?.syncConcurrency}><Input id="batch-sync-concurrency" type="number" min={1} max={50} {...form.register("batch.syncConcurrency", { valueAsNumber: true })} /></SettingsField>
              <SettingsField controlId="batch-refresh-concurrency" label={t("settings.batch.refreshConcurrency")} description={t("settings.batch.refreshConcurrencyHelp")} error={errors.batch?.refreshConcurrency}><Input id="batch-refresh-concurrency" type="number" min={1} max={50} {...form.register("batch.refreshConcurrency", { valueAsNumber: true })} /></SettingsField>
              <SettingsField controlId="batch-random-delay" label={t("settings.batch.randomDelay")} description={t("settings.batch.randomDelayHelp")} error={errors.batch?.randomDelay}><Input id="batch-random-delay" type="number" min={0} max={5_000} step={10} {...form.register("batch.randomDelay", { valueAsNumber: true })} /></SettingsField>
            </SettingsSection>

            <SettingsSection title={t("settings.routing.title")}>
              <SettingsField controlId="routing-sticky-ttl" label={t("settings.routing.stickyTTL")} description={t("settings.routing.stickyTTLHelp")} error={errors.routing?.stickyTTL}><Controller control={form.control} name="routing.stickyTTL" render={({ field }) => <DurationInput id="routing-sticky-ttl" value={field.value} onChange={field.onChange} />} /></SettingsField>
              <SettingsField controlId="routing-cooldown-base" label={t("settings.routing.cooldownBase")} description={t("settings.routing.cooldownBaseHelp")} error={errors.routing?.cooldownBase}><Controller control={form.control} name="routing.cooldownBase" render={({ field }) => <DurationInput id="routing-cooldown-base" value={field.value} onChange={field.onChange} />} /></SettingsField>
              <SettingsField controlId="routing-cooldown-max" label={t("settings.routing.cooldownMax")} description={t("settings.routing.cooldownMaxHelp")} error={errors.routing?.cooldownMax}><Controller control={form.control} name="routing.cooldownMax" render={({ field }) => <DurationInput id="routing-cooldown-max" value={field.value} onChange={field.onChange} />} /></SettingsField>
              <SettingsField controlId="routing-capacity-wait" label={t("settings.routing.capacityWait", { defaultValue: "Saturated account wait" })} description={t("settings.routing.capacityWaitHelp")} error={errors.routing?.capacityWait}><Controller control={form.control} name="routing.capacityWait" render={({ field }) => <DurationInput id="routing-capacity-wait" value={field.value} onChange={field.onChange} />} /></SettingsField>
              <SettingsField controlId="routing-image-capacity-wait" label={t("settings.routing.imageCapacityWait")} description={t("settings.routing.imageCapacityWaitHelp")} error={errors.routing?.imageCapacityWait}><Controller control={form.control} name="routing.imageCapacityWait" render={({ field }) => <DurationInput id="routing-image-capacity-wait" value={field.value} onChange={field.onChange} />} /></SettingsField>
              <SettingsField controlId="routing-max-attempts" label={t("settings.routing.maxAttempts")} description={t("settingsRoutingAttempts.help")} error={errors.routing?.maxAttempts}>
                <Controller control={form.control} name="routing.maxAttempts" render={({ field }) => (
                  <AttemptsInput id="routing-max-attempts" field={field} onUnlimited={() => setUnlimitedAttemptsConfirm(true)} />
                )} />
              </SettingsField>
              <SettingsField controlId="routing-video-max-attempts" label={t("settings.routing.videoMaxAttempts")} description={t("settings.routing.videoMaxAttemptsHelp")} error={errors.routing?.videoMaxAttempts}>
                <Controller control={form.control} name="routing.videoMaxAttempts" render={({ field }) => (
                  <AttemptsInput id="routing-video-max-attempts" field={field} />
                )} />
              </SettingsField>
              <SettingsSwitch control={form.control} name="routing.preferFreeBuild" controlId="routing-prefer-free-build" label={t("settings.routing.preferFreeBuild")} description={t("settings.routing.preferFreeBuildHelp")} />
              <SettingsSwitch control={form.control} name="routing.markBuildChatDeniedAsReauth" controlId="routing-mark-build-chat-denied-as-reauth" label={t("settings.routing.markBuildChatDeniedAsReauth")} description={t("settings.routing.markBuildChatDeniedAsReauthHelp")} />
              <SettingsSwitch control={form.control} name="routing.accountIsolatedConnections" controlId="routing-account-isolated-connections" label={t("settings.routing.accountIsolatedConnections")} description={t("settings.routing.accountIsolatedConnectionsHelp")} />
              <SettingsSwitch control={form.control} name="routing.segmentedSelector.enabled" controlId="routing-segmented-selector-enabled" label={t("settingsRoutingSegmented.enabled")} description={t("settingsRoutingSegmented.enabledHelp")} />
              <SettingsField controlId="routing-segmented-min-candidates" label={t("settingsRoutingSegmented.minCandidates")} description={t("settingsRoutingSegmented.minCandidatesHelp")} error={errors.routing?.segmentedSelector?.minCandidates}><Input id="routing-segmented-min-candidates" type="number" min={100} max={1_000_000} disabled={!segmentedSelectorEnabled} {...form.register("routing.segmentedSelector.minCandidates", { valueAsNumber: true })} /></SettingsField>
              <SettingsField controlId="routing-segmented-window-size" label={t("settingsRoutingSegmented.windowSize")} description={t("settingsRoutingSegmented.windowSizeHelp")} error={errors.routing?.segmentedSelector?.windowSize}><Input id="routing-segmented-window-size" type="number" min={8} max={256} disabled={!segmentedSelectorEnabled} {...form.register("routing.segmentedSelector.windowSize", { valueAsNumber: true })} /></SettingsField>
              <AlertDialog open={unlimitedAttemptsConfirm} onOpenChange={setUnlimitedAttemptsConfirm}>
                <AlertDialogContent>
                  <AlertDialogHeader>
                    <AlertDialogTitle>{t("settingsRoutingAttempts.unlimitedTitle")}</AlertDialogTitle>
                    <AlertDialogDescription>{t("settingsRoutingAttempts.unlimitedDescription")}</AlertDialogDescription>
                  </AlertDialogHeader>
                  <AlertDialogFooter>
                    <AlertDialogCancel>{t("common.cancel")}</AlertDialogCancel>
                    <AlertDialogAction
                      className="bg-destructive text-white hover:bg-destructive/90"
                      onClick={() => {
                        form.setValue("routing.maxAttempts", UNLIMITED_ROUTING_ATTEMPTS, { shouldDirty: true, shouldTouch: true, shouldValidate: true });
                        setUnlimitedAttemptsConfirm(false);
                      }}
                    >
                      {t("settingsRoutingAttempts.unlimitedConfirm")}
                    </AlertDialogAction>
                  </AlertDialogFooter>
                </AlertDialogContent>
              </AlertDialog>
            </SettingsSection>

            <SettingsSection title={t("settings.clientKeys.title")}>
              <SettingsField controlId="client-key-default-rpm" label={t("settings.clientKeys.rpmLimit")} description={t("settings.clientKeys.rpmLimitHelp")} error={errors.clientKeyDefaults?.rpmLimit}><Input id="client-key-default-rpm" type="number" min={1} max={100_000} {...form.register("clientKeyDefaults.rpmLimit", { valueAsNumber: true })} /></SettingsField>
              <SettingsField controlId="client-key-default-concurrency" label={t("settings.clientKeys.maxConcurrent")} description={t("settings.clientKeys.maxConcurrentHelp")} error={errors.clientKeyDefaults?.maxConcurrent}><Input id="client-key-default-concurrency" type="number" min={1} max={1_024} {...form.register("clientKeyDefaults.maxConcurrent", { valueAsNumber: true })} /></SettingsField>
            </SettingsSection>
          </SettingsPane>

          <SettingsPane value="audit">
            <SettingsSection title={t("settings.audit.retentionTitle")}>
              <SettingsField
                controlId="audit-retention-days"
                label={t("settings.audit.retentionDays")}
                description={t("settings.audit.retentionDaysHelp")}
                error={errors.audit?.retentionDays}
              >
                <Input
                  id="audit-retention-days"
                  type="number"
                  min={0}
                  max={365}
                  {...form.register("audit.retentionDays", { valueAsNumber: true })}
                />
              </SettingsField>
            </SettingsSection>

            <SettingsSection title={t("settings.audit.performanceTitle")}>
              <SettingsField
                controlId="audit-buffer-size"
                label={t("settings.audit.bufferSize")}
                description={t("settings.audit.bufferSizeHelp")}
                badge={t("settings.restartRequired")}
                error={errors.audit?.bufferSize}
              >
                <Input
                  id="audit-buffer-size"
                  type="number"
                  min={1}
                  max={262_144}
                  {...form.register("audit.bufferSize", { valueAsNumber: true })}
                />
              </SettingsField>
              <SettingsField
                controlId="audit-batch-size"
                label={t("settings.audit.batchSize")}
                description={t("settings.audit.batchSizeHelp")}
                error={errors.audit?.batchSize}
              >
                <Input
                  id="audit-batch-size"
                  type="number"
                  min={1}
                  max={4_096}
                  {...form.register("audit.batchSize", { valueAsNumber: true })}
                />
              </SettingsField>
              <SettingsField
                controlId="audit-commit-delay"
                label={t("settings.audit.commitDelay")}
                description={t("settings.audit.commitDelayHelp")}
                error={errors.audit?.commitDelayMS}
              >
                <Input
                  id="audit-commit-delay"
                  type="number"
                  min={1}
                  max={50}
                  {...form.register("audit.commitDelayMS", { valueAsNumber: true })}
                />
              </SettingsField>
            </SettingsSection>
          </SettingsPane>

          <SettingsPane value="accounts">
            <SettingsSection title={t("settings.accounts.degradedAccountTitle")}>
              <SettingsSwitch control={form.control} name="accounts.autoDisableDegradedAccounts" controlId="accounts-auto-disable-degraded" label={t("settings.accounts.autoDisableDegradedAccounts")} description={t("settings.accounts.autoDisableDegradedAccountsHelp")} />
            </SettingsSection>

            <SettingsSection title={t("settings.accounts.invalidationTitle")}>
              <SettingsSwitch control={form.control} name="accounts.markBuildForbiddenReauth" controlId="accounts-mark-build-forbidden-reauth" label={t("settingsBuildForbidden.markInvalid")} description={t("settingsBuildForbidden.markInvalidHelp")} />
              <SettingsField
                controlId="accounts-build-forbidden-reauth-codes"
                label={t("settingsBuildForbidden.codes")}
                description={t("settingsBuildForbidden.codesHelp")}
                error={errors.accounts?.buildForbiddenReauthCodes ? t("settingsBuildForbidden.codesInvalid") : undefined}
              >
                <Textarea
                  id="accounts-build-forbidden-reauth-codes"
                  className="min-h-24 font-mono"
                  disabled={!buildForbiddenReauthEnabled}
                  placeholder={t("settingsBuildForbidden.codesPlaceholder")}
                  {...form.register("accounts.buildForbiddenReauthCodes")}
                />
              </SettingsField>
            </SettingsSection>

            <SettingsSection title={t("settings.accounts.botRiskSchedulingTitle")}>
              <SettingsSwitch control={form.control} name="accounts.excludeBuildBotFlaggedFromScheduling" controlId="accounts-exclude-build-bot-flagged" label={t("settings.accounts.excludeBuildBotFlaggedFromScheduling")} description={t("settings.accounts.excludeBuildBotFlaggedFromSchedulingHelp")} />
            </SettingsSection>

            <SettingsSection title={t("settings.accounts.cleanupTitle")}>
              <SettingsField toggle controlId="accounts-auto-clean-reauth-enabled" label={t("settings.accounts.autoCleanReauthEnabled")} description={t("settings.accounts.autoCleanReauthEnabledHelp")}>
                <Controller control={form.control} name="accounts.autoCleanReauthEnabled" render={({ field }) => (
                  <div className="flex h-9 items-center">
                    <Switch
                      id="accounts-auto-clean-reauth-enabled"
                      checked={Boolean(field.value)}
                      onCheckedChange={(checked) => {
                        if (checked) {
                          setAutoCleanConfirm("autoCleanReauthEnabled");
                          return;
                        }
                        field.onChange(false);
                        form.setValue("accounts.autoCleanIncludeDisabled", false, { shouldDirty: true, shouldTouch: true });
                      }}
                    />
                  </div>
                )} />
              </SettingsField>
              <SettingsField toggle controlId="accounts-auto-delete-console-unlinked" label={t("settings.accounts.autoDeleteConsoleUnlinked")} description={t("settings.accounts.autoDeleteConsoleUnlinkedHelp")}>
                <Controller control={form.control} name="accounts.autoDeleteConsoleUnlinked" render={({ field }) => (
                  <div className="flex h-9 items-center">
                    <Switch id="accounts-auto-delete-console-unlinked" checked={Boolean(field.value)}
                      onCheckedChange={(checked) => checked ? setAutoCleanConfirm("autoDeleteConsoleUnlinked") : field.onChange(false)} />
                  </div>
                )} />
              </SettingsField>
              <SettingsField controlId="accounts-auto-clean-reauth-interval" label={t("settings.accounts.autoCleanReauthInterval")} description={t("settings.accounts.autoCleanReauthIntervalHelp")} error={errors.accounts?.autoCleanReauthInterval}>
                <Controller control={form.control} name="accounts.autoCleanReauthInterval" render={({ field }) => (
                  <DurationInput id="accounts-auto-clean-reauth-interval" value={field.value} onChange={field.onChange} disabled={!autoCleanEnabled} />
                )} />
              </SettingsField>
              <SettingsField controlId="accounts-auto-clean-reauth-min-age" label={t("settings.accounts.autoCleanReauthMinAge")} description={t("settings.accounts.autoCleanReauthMinAgeHelp")} error={errors.accounts?.autoCleanReauthMinAge}>
                <Controller control={form.control} name="accounts.autoCleanReauthMinAge" render={({ field }) => (
                  <DurationInput id="accounts-auto-clean-reauth-min-age" value={field.value} onChange={field.onChange} disabled={!autoCleanEnabled} />
                )} />
              </SettingsField>
              <SettingsField toggle controlId="accounts-auto-clean-include-disabled" label={t("settings.accounts.autoCleanIncludeDisabled")} description={t("settings.accounts.autoCleanIncludeDisabledHelp")}>
                <Controller control={form.control} name="accounts.autoCleanIncludeDisabled" render={({ field }) => (
                  <div className="flex h-9 items-center">
                    <Switch
                      id="accounts-auto-clean-include-disabled"
                      checked={Boolean(field.value)}
                      disabled={!autoCleanEnabled}
                      onCheckedChange={(checked) => {
                        if (checked) {
                          setAutoCleanConfirm("autoCleanIncludeDisabled");
                          return;
                        }
                        field.onChange(false);
                      }}
                    />
                  </div>
                )} />
              </SettingsField>
              <AlertDialog open={autoCleanConfirm !== null} onOpenChange={(open) => { if (!open) setAutoCleanConfirm(null); }}>
                <AlertDialogContent>
                  <AlertDialogHeader>
                    <AlertDialogTitle>{autoCleanConfirm && t(cleanupPrompts[autoCleanConfirm].title)}</AlertDialogTitle>
                    <AlertDialogDescription>{autoCleanConfirm && t(cleanupPrompts[autoCleanConfirm].description)}</AlertDialogDescription>
                  </AlertDialogHeader>
                  <AlertDialogFooter>
                    <AlertDialogCancel>{t("common.cancel")}</AlertDialogCancel>
                    <AlertDialogAction
                      className="bg-destructive text-white hover:bg-destructive/90"
                      onClick={() => {
                        if (autoCleanConfirm) {
                          form.setValue(`accounts.${autoCleanConfirm}`, true, { shouldDirty: true, shouldTouch: true, shouldValidate: true });
                        }
                        setAutoCleanConfirm(null);
                      }}
                    >
                      {t("settings.accounts.autoCleanConfirm")}
                    </AlertDialogAction>
                  </AlertDialogFooter>
                </AlertDialogContent>
              </AlertDialog>
            </SettingsSection>
          </SettingsPane>

          <SettingsPane value="about">
            <VersionUpdateSection />
          </SettingsPane>
        </SettingsNavigation>
      )}
    </form>
  );
}
