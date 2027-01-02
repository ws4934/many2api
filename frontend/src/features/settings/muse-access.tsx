import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { ArrowUpRight, ChevronDown, Cloud, Globe, KeyRound, Mail, Mailbox, RefreshCw, Undo2 } from "lucide-react";
import { useState } from "react";
import { useTranslation } from "react-i18next";
import { useBeforeUnload } from "react-router-dom";
import { toast } from "sonner";

import { Button } from "@/components/ui/button";
import { Dialog, DialogContent, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Spinner } from "@/components/ui/spinner";
import { ApiError } from "@/shared/api/client";
import { formatNumber } from "@/shared/lib/format";
import { getEmailInventory, updateMuseCredential, type MuseBindings, type MuseService, type SettingsSnapshotDTO } from "./settings-api";
import { SettingsSection } from "./settings-fields";
import { omniMailRequiresEmail, serviceBindingSchema } from "./settings-model";

type Binding = {
  service: MuseService;
  title: string;
  identity: string;
  endpoint: string;
  stored: boolean;
};

function serviceBindings(reg: MuseBindings): Binding[] {
  return [
    { service: "omnimail", title: "OmniMail", identity: reg.omnimailEmail, endpoint: reg.omnimailBaseURL, stored: reg.omnimailPasswordConfigured },
    { service: "gmail", title: "Gmail OAuth", identity: reg.gmailOAuthClientID, endpoint: reg.gmailOAuthRedirectURI, stored: reg.gmailOAuthClientSecretConfigured },
  ];
}

type OnSaved = (saved: SettingsSnapshotDTO, previousRevision: string) => Promise<void>;

export function MuseAccess({ snapshot, onSaved }: { snapshot: SettingsSnapshotDTO; onSaved: OnSaved }) {
  const { t } = useTranslation();
  const [editor, setEditor] = useState<{ binding: Binding; revision: string } | null>(null);
  return (
    <SettingsSection title={t("settingsMuse.credentials")}>
      <ul className="grid divide-y @min-[540px]:grid-cols-2 @min-[540px]:divide-x @min-[540px]:divide-y-0 @min-[540px]:py-4">
        {serviceBindings(snapshot.config.providerMuse.registration).map((binding) => {
          const action = t(binding.stored || binding.identity ? "common.edit" : "museAccess.configure");
          return (
            <li key={binding.service} className="flex items-center gap-3 py-3 @min-[540px]:py-0 @min-[540px]:first:pr-5 @min-[540px]:last:pl-5">
              {binding.service === "gmail"
                ? <KeyRound className="size-9 shrink-0 rounded-lg bg-sky-500/10 p-2 text-sky-700 dark:text-sky-400" />
                : <Mail className="size-9 shrink-0 rounded-lg bg-teal-500/10 p-2 text-teal-700 dark:text-teal-400" />}
              <div className="min-w-0 flex-1">
                <h3 className="text-sm font-medium">{binding.title}</h3>
                <p className="mt-0.5 flex items-center gap-1.5 text-xs text-muted-foreground">
                  <span className={binding.stored ? "size-1.5 rounded-full bg-teal-600 dark:bg-teal-400" : "size-1.5 rounded-full bg-muted-foreground/50"} />
                  {t(`museAccess.${binding.service}.${binding.stored ? "stored" : "missing"}`)}
                </p>
              </div>
              <Button type="button" variant="outline" aria-label={action + " " + binding.title} aria-haspopup="dialog"
                onClick={() => setEditor({ binding, revision: snapshot.revision })}>{action}</Button>
            </li>
          );
        })}
      </ul>
      <EmailInventory />
      {editor && <BindingEditor {...editor} onSaved={onSaved} stale={snapshot.revision !== editor.revision} close={() => setEditor(null)} />}
    </SettingsSection>
  );
}

function BindingEditor({ binding, revision, stale, onSaved, close }: {
  binding: Binding; revision: string; stale: boolean; onSaved: OnSaved; close: () => void;
}) {
  const { t } = useTranslation();
  const client = useQueryClient();
  const gmail = binding.service === "gmail";
  const [identity, setIdentity] = useState(binding.identity);
  const [endpoint, setEndpoint] = useState(binding.endpoint);
  const [secret, setSecret] = useState("");
  const [clearSecret, setClear] = useState(false);
  const emailRequired = !gmail && omniMailRequiresEmail(secret);
  const edited = identity !== binding.identity || endpoint !== binding.endpoint || !!secret || clearSecret;
  const save = useMutation({
    retry: false, gcTime: 0, networkMode: "always",
    mutationFn: async () => {
      const edit = serviceBindingSchema.safeParse({ identity, endpoint, secret, clearSecret });
      if (!edit.success) throw new Error(t("settings.invalidValue"));
      return updateMuseCredential(binding.service, revision, { ...edit.data, secret: edit.data.secret || undefined });
    },
    onSuccess: async (saved) => {
      await onSaved(saved, revision);
      close();
      toast.success(t("museAccess.saved", { service: binding.title }));
    },
    onError: (error) => {
      if (error instanceof ApiError && error.status === 409) void client.invalidateQueries({ queryKey: ["settings"], exact: true });
    },
  });
  useBeforeUnload((event) => { if (edited) event.preventDefault(); });
  const pending = save.isPending;
  const conflict = stale || (save.error instanceof ApiError && save.error.status === 409);
  const needsReplacement = binding.stored && !clearSecret && !secret &&
    (identity.trim() !== binding.identity.trim() ||
      (!gmail && endpoint.trim().replace(/\/+$/, "") !== binding.endpoint.trim().replace(/\/+$/, "")));
  const secretLabel = t(gmail ? "settingsMuse.gmailOAuthClientSecret" : "settingsMuse.omnimailPassword");
  return (
    <Dialog open onOpenChange={(open) => { if (!open && !pending) close(); }}>
      <DialogContent className="max-h-[90dvh] max-w-md overflow-y-auto rounded-xl" aria-describedby={undefined}
        onInteractOutside={(event) => { if (edited) event.preventDefault(); }}>
        <DialogHeader className="text-left"><DialogTitle className="font-semibold">{binding.title}</DialogTitle></DialogHeader>
        <form className="space-y-5" onSubmit={(event) => {
          event.preventDefault();
          event.stopPropagation(); // The portal still bubbles to the global settings form.
          if (edited && !pending && !conflict && !needsReplacement) save.mutate();
        }}>
          <fieldset disabled={pending} className="min-w-0 space-y-4 [&_input]:h-9 [&_input]:text-sm">
            <div className="space-y-2">
              <Label htmlFor="binding-identity">{t(gmail ? "settingsMuse.gmailOAuthClientID" : "settingsMuse.omnimailEmail")}</Label>
              <Input id="binding-identity" autoComplete="off" maxLength={gmail ? 512 : 320} value={identity}
                required={emailRequired} pattern={emailRequired ? ".*\\S.*" : undefined} onChange={(event) => setIdentity(event.target.value)} />
            </div>
            <div className="space-y-2">
              <Label htmlFor="binding-endpoint">{t(gmail ? "settingsMuse.gmailOAuthRedirectURI" : "settingsMuse.omnimailBaseURL")}</Label>
              <Input id="binding-endpoint" type="url" maxLength={2048} autoComplete="off" value={endpoint} onChange={(event) => setEndpoint(event.target.value)}
                placeholder={gmail ? "http://127.0.0.1" : undefined} />
              {gmail && <p className="text-xs leading-5 text-muted-foreground">{t("settingsMuse.gmailRedirectHelp")}</p>}
            </div>
            <div className="space-y-2">
              <Label htmlFor="binding-secret">{secretLabel}</Label>
              <Input id="binding-secret" type="password" autoComplete="new-password" maxLength={512} disabled={clearSecret} value={secret}
                placeholder={clearSecret ? t("settingsMuse.passwordPendingClear") : binding.stored ? t("settingsMuse.passwordSaved") : gmail ? "" : "om_sk_…"}
                onChange={(event) => setSecret(event.target.value)} />
              {(binding.stored || gmail) && (
                <div className="flex flex-wrap items-center justify-between gap-x-3">
                  {binding.stored && (
                    <Button variant="ghost" type="button" className="-ml-2 px-2 text-destructive" onClick={() => { setSecret(""); setClear(!clearSecret); }}>
                      {clearSecret && <Undo2 />}{t(clearSecret ? "settingsMuse.undo" : `museAccess.${binding.service}.clear`)}
                    </Button>
                  )}
                  {gmail && (
                    <a href="https://myaccount.google.com/connections" target="_blank" rel="noreferrer" className="inline-flex items-center gap-1 text-xs text-muted-foreground hover:text-foreground hover:underline">
                      {t("museAccess.googleAccess")}<ArrowUpRight className="size-3" />
                    </a>
                  )}
                </div>
              )}
            </div>
            {(conflict || needsReplacement || save.error) && (
              <p role="alert" className="text-sm text-destructive">
                {conflict ? t("museAccess.conflict") : needsReplacement ? t("museAccess.replace") : save.error?.message}
              </p>
            )}
          </fieldset>
          <DialogFooter className="flex-row justify-end gap-2 border-t pt-4 sm:space-x-0">
            <Button type="button" variant="outline" disabled={pending} onClick={close}>{t("common.cancel")}</Button>
            <Button type="submit" variant={clearSecret ? "destructive" : "default"} disabled={pending || !edited || conflict || needsReplacement}>
              {pending && <Spinner />}{t(clearSecret ? "museAccess.confirmClear" : "common.save")}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}

const resourceIcons = { gmail: Mail, icloud: Cloud, domain: Globe, other: Mailbox };

function UsageCell({ total, used }: { total: number; used: number }) {
  const percent = total ? used / total * 100 : 0;
  return (
    <td className="hidden w-[32%] @min-[540px]:table-cell">
      <div className="flex items-center gap-2 pl-5">
        <div aria-hidden className="h-1.5 flex-1 overflow-hidden rounded-full bg-foreground/10">
          <div className="h-full rounded-full bg-teal-600 dark:bg-teal-400" style={{ width: `${percent}%` }} />
        </div>
        <span className="w-11">{total ? Math.round(percent) + "%" : "—"}</span>
      </div>
    </td>
  );
}

function EmailInventory() {
  const [expanded, setExpanded] = useState(false);
  const { t, i18n } = useTranslation();
  const query = useQuery({
    queryKey: ["muse-email-pool", "inventory"], queryFn: getEmailInventory, staleTime: 0, refetchOnWindowFocus: true,
  });
  const refresh = () => void query.refetch();
  const rows = Object.entries(query.data ?? {});
  const fmt = (n: number) => formatNumber(n, i18n.language, 0);
  const totals = rows.reduce((sum, [, row]) => ({
    total: sum.total + row.total, used: sum.used + row.used, stored: sum.stored + row.stored,
  }), { total: 0, used: 0, stored: 0 });
  return (
    <section className="border-t" aria-labelledby="resources">
      <div className="flex items-center gap-2">
        <button type="button" className="flex min-h-14 min-w-0 flex-1 flex-wrap items-center gap-x-3 gap-y-1 rounded py-2 text-left hover:text-teal-700 dark:hover:text-teal-400"
          aria-expanded={expanded} aria-controls="inventory" disabled={!rows.length || query.isError} onClick={() => setExpanded(!expanded)}>
          <span id="resources" className="flex items-center gap-2 text-sm font-medium">
            {t("museAccess.resources")}
            {rows.length > 0 && !query.isError && <ChevronDown className={expanded ? "size-4 rotate-180" : "size-4"} />}
          </span>
          <span className="ml-auto text-xs text-muted-foreground tabular-nums">
            {query.isError ? <span role="alert" className="text-destructive">{query.error.message}</span> :
              query.isPending ? <Spinner /> : !rows.length ? t("museRegister.poolEmptyList") : (
                <>{t("museAccess.used")} <strong className="font-medium text-foreground">{fmt(totals.used)} / {fmt(totals.total)}</strong></>
              )}
          </span>
        </button>
        <Button type="button" variant="ghost" size="icon" className="-mr-2 text-muted-foreground"
          aria-label={t("common.refresh")} onClick={refresh} disabled={query.isFetching}>
          <RefreshCw className={query.isFetching ? "animate-spin" : undefined} />
        </Button>
      </div>
      <div id="inventory" hidden={!expanded || !rows.length || query.isError} className="mb-4 overflow-x-auto rounded-lg border">
        <table aria-labelledby="resources" className="w-full text-right text-[13px] tabular-nums [&_tr>*]:px-2 [&_tr>*:first-child]:pl-4 [&_tr>*:last-child]:pr-5 [&_tr>*:nth-child(4)]:pr-4">
          <thead className="bg-muted/60 text-xs text-muted-foreground">
            <tr className="[&_th]:h-10 [&_th]:font-medium">
              <th className="text-left">{t("museAccess.type")}</th>
              <th>{t("museAccess.total")}</th>
              <th>{t("museAccess.stored")}</th>
              <th>{t("museAccess.used")}</th>
              <th className="hidden @min-[540px]:table-cell">{t("museAccess.usage")}</th>
            </tr>
          </thead>
          <tbody>
            {rows.map(([kind, row]) => {
              const Icon = resourceIcons[kind as keyof typeof resourceIcons] ?? Mailbox;
              return (
                <tr key={kind} className="h-12 border-t hover:bg-muted/30">
                  <th scope="row" className="text-left font-medium">
                    <span className="inline-flex items-center gap-2 align-middle"><Icon className="size-4 shrink-0 text-muted-foreground" />{t(`museAccess.kinds.${kind}`)}</span>
                  </th>
                  <td>{fmt(row.total)}</td><td>{fmt(row.stored)}</td><td>{fmt(row.used)}</td>
                  <UsageCell total={row.total} used={row.used} />
                </tr>
              );
            })}
          </tbody>
          <tfoot className="border-t bg-muted/40 font-semibold">
            <tr className="h-11"><th scope="row" className="text-left">{t("museAccess.overview")}</th>
              <td>{fmt(totals.total)}</td><td>{fmt(totals.stored)}</td><td>{fmt(totals.used)}</td>
              <UsageCell total={totals.total} used={totals.used} />
            </tr>
          </tfoot>
        </table>
      </div>
    </section>
  );
}
