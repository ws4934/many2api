import { Blocks, CircleAlert, FileClock, Globe, Info, MessageSquare, Network, Palette, SlidersHorizontal, Terminal, Users, Video } from "lucide-react";
import { Fragment, useEffect, useMemo, useRef, type ReactNode } from "react";
import type { FieldErrors, FormState } from "react-hook-form";
import { useTranslation } from "react-i18next";
import { useSearchParams } from "react-router-dom";

import { Select, SelectContent, SelectGroup, SelectItem, SelectLabel, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { useAuth } from "@/shared/auth/use-auth";
import { preferredOption, readPreference, writePreference } from "@/shared/lib/admin-preferences";
import type { SettingsForm } from "./settings-model";

const groups = [
  {
    title: "settings.groups.providers",
    tabs: [
      { value: "build", label: "models.providerGrokBuild", icon: Blocks },
      { value: "web", label: "settings.web.title", icon: Globe },
      { value: "console", label: "console.name", icon: Terminal },
      { value: "chatgpt", label: "settingsChatGPT.title", icon: MessageSquare },
      { value: "adobe", label: "settingsAdobe.title", icon: Palette },
      { value: "muse", label: "settingsMuse.title", icon: Video },
    ],
  },
  {
    title: "settings.groups.gateway",
    tabs: [
      { value: "delivery", label: "settings.groups.delivery", icon: Network },
      { value: "policies", label: "settings.groups.policies", icon: SlidersHorizontal },
      { value: "audit", label: "settings.audit.tabTitle", icon: FileClock },
      { value: "accounts", label: "settings.accounts.title", icon: Users },
      { value: "about", label: "updates.title", icon: Info },
    ],
  },
] as const;

type Tab = typeof groups[number]["tabs"][number];
const tabs: Tab[] = groups.flatMap((group): readonly Tab[] => group.tabs);
const tabIds = tabs.map((item) => item.value);

function markedTabs(fields: Props["errors"] | Props["dirtyFields"]): Record<Tab["value"], boolean> {
  const delivery = ["mediaConcurrency", "flareSolverrURL", "clearanceMode", "clearanceTimeout", "clearanceRefresh"];
  const web = Object.keys(fields.providerWeb ?? {});
  return {
    build: !!fields.providerBuild, console: !!fields.providerConsole, chatgpt: !!fields.providerChatGPT,
    adobe: !!fields.providerAdobe, muse: !!fields.providerMuse,
    web: web.some((name) => !delivery.includes(name)),
    delivery: !!(fields.media || fields.frontend) || web.some((name) => delivery.includes(name)),
    policies: !!(fields.server || fields.batch || fields.routing || fields.clientKeyDefaults),
    audit: !!fields.audit, accounts: !!fields.accounts, about: false,
  };
}

type Props = {
  children: ReactNode;
  errors: FieldErrors<SettingsForm>;
  dirtyFields: FormState<SettingsForm>["dirtyFields"];
  submitCount: number;
  saving: boolean;
  onDelivery: (opened: boolean) => void;
};

export function SettingsNavigation({ children, errors, dirtyFields, submitCount, saving, onDelivery }: Props) {
  const { t } = useTranslation();
  const adminId = useAuth().admin?.id;
  const [params, setParams] = useSearchParams();
  const active = useMemo(() => {
    const preferred = readPreference(adminId, "settings.tab");
    return preferredOption(tabIds, params.get("tab"), preferred === "credentials" ? "muse" : preferred);
  }, [adminId, params]);
  const invalid = markedTabs(errors);
  const dirty = markedTabs(dirtyFields);
  const content = useRef<HTMLFieldSetElement>(null);
  const handled = useRef(0);

  function select(value: string) {
    if (active === value) return;
    window.scrollTo({ top: 0 });
    const next = new URLSearchParams(params);
    next.set("tab", value);
    setParams(next, { replace: true, preventScrollReset: true });
  }

  useEffect(() => {
    writePreference(adminId, "settings.tab", active);
    if (active === "delivery") onDelivery(true);
  }, [active, adminId, onDelivery]);

  // Wait for the selected pane before focusing an invalid field.
  useEffect(() => {
    if (handled.current === submitCount) return;
    if (submitCount && !invalid[active]) {
      const first = tabs.find((tab) => invalid[tab.value]);
      if (first) {
        select(first.value);
        return;
      }
    }
    handled.current = submitCount;
    if (!submitCount) return;
    const field = content.current?.querySelector<HTMLElement>('[data-state="active"][role="tabpanel"] [data-invalid]');
    field?.scrollIntoView({ block: "center" });
    field?.querySelector<HTMLElement>("input, textarea, button")?.focus({ preventScroll: true });
  });

  function label({ label, icon: Icon, value }: Tab) {
    return (
      <span className="flex min-w-0 flex-1 items-center gap-2.5">
        <Icon className="size-4 shrink-0" aria-hidden />
        {t(label)}
        {invalid[value] ? <CircleAlert className="ml-auto size-4 shrink-0 text-destructive" aria-label={t("settings.invalidValue")} />
          : dirty[value] && <span role="img" aria-label={t("settings.unsaved")} className="ml-auto size-1.5 shrink-0 rounded-full bg-amber-500" />}
      </span>
    );
  }

  return (
    <Tabs value={active} orientation="vertical" onValueChange={select} className="min-w-0 gap-4 pt-4 lg:flex-row lg:pt-6 lg:items-start lg:gap-7 xl:gap-10">
      <div className="sticky top-28 z-20 bg-background pb-2 lg:hidden">
        <Select value={active} onValueChange={select}>
          <SelectTrigger className="h-10 rounded-lg text-sm" aria-label={t("settings.title")}><SelectValue /></SelectTrigger>
          <SelectContent className="max-h-[60dvh]">
            {groups.map((group) => (
              <SelectGroup key={group.title}>
                <SelectLabel>{t(group.title)}</SelectLabel>
                {group.tabs.map((tab) => <SelectItem key={tab.value} className="min-h-9 text-sm" value={tab.value}>{label(tab)}</SelectItem>)}
              </SelectGroup>
            ))}
          </SelectContent>
        </Select>
      </div>
      <TabsList aria-label={t("settings.title")} className="sticky top-24 hidden h-auto max-h-[calc(100dvh-7rem)] w-44 shrink-0 flex-col items-stretch gap-0.5 overflow-y-auto rounded-none bg-transparent p-0 lg:flex xl:w-48 [&>span]:rounded-lg [&>span]:bg-accent [&>span]:shadow-none">
        {groups.map((group, index) => (
          <Fragment key={group.title}>
            <div className={index ? "mt-4 border-t px-3 pt-5 pb-2" : "px-3 py-2"}>
              <span className="text-xs font-medium text-muted-foreground">{t(group.title)}</span>
            </div>
            {group.tabs.map((tab) => (
              <TabsTrigger key={tab.value} value={tab.value} className="h-9 shrink-0 rounded-lg text-[13px] font-normal focus-visible:ring-inset data-[state=active]:font-semibold">
                {label(tab)}
              </TabsTrigger>
            ))}
          </Fragment>
        ))}
      </TabsList>
      <fieldset disabled={saving} ref={content} className="min-w-0 flex-1">{children}</fieldset>
    </Tabs>
  );
}

export function SettingsPane({ value, children, lazy }: { value: Tab["value"]; children: ReactNode; lazy?: boolean }) {
  return (
    <TabsContent value={value} forceMount={lazy ? undefined : true} className="m-0 space-y-7 data-[state=inactive]:hidden">
      {children}
    </TabsContent>
  );
}
