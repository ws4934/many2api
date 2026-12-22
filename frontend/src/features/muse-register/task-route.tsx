import { useQuery } from "@tanstack/react-query";
import { X } from "lucide-react";
import { useState } from "react";
import { useTranslation } from "react-i18next";
import { Button } from "@/components/ui/button";
import { Label } from "@/components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Switch } from "@/components/ui/switch";
import { EgressProxyProfiles, ProxyProfilePicker } from "@/features/settings/egress-proxy-profiles";
import { listEgressNodes } from "@/features/settings/settings-api";
import { maxBackupProxies } from "./registration-view";

export function RegistrationProxy({ value, onChange, login }: { value: string; login?: boolean; onChange: (id: string) => void }) {
  const { t } = useTranslation();
  const [library, setLibrary] = useState<"create" | "manage" | null>(null);
  return (
    <div className="min-w-0 space-y-1.5">
      <div className="flex items-center justify-between gap-2">
        <Label htmlFor="muse-reg-proxy">{t(login ? "museRegister.loginProxy" : "museRegister.proxy")}</Label>
        <Button type="button" variant="link" className="h-auto px-0 text-xs" onClick={() => setLibrary("manage")}>
          {t("egressProxyProfiles.libraryTitle")}
        </Button>
      </div>
      <ProxyProfilePicker id="muse-reg-proxy" usage="task" emptyLabel={t(login ? "museRegister.loginDefaultRoute" : "museRegister.direct")} value={value}
        onChange={onChange} onCreate={() => setLibrary("create")} />
      {library && <EgressProxyProfiles open startCreating={library === "create"}
        onOpenChange={(open) => { if (!open) setLibrary(null); }}
        onCreated={(profile) => {
          if (library === "create") {
            onChange(profile.id);
            setLibrary(null);
          }
        }} />}
    </div>
  );
}

export function BackupProxies({ primary, sticky, enabled, onEnabledChange, ids, onChange }: {
  primary: string; sticky: boolean; enabled: boolean; onEnabledChange: (value: boolean) => void;
  ids: string[]; onChange: (ids: string[]) => void;
}) {
  const { t } = useTranslation();
  const [creating, setCreating] = useState<number | null>(null);
  const select = (index: number, id: string) => {
    if (id && (id === primary || ids.includes(id))) return;
    const next = [...ids];
    if (id) next[index] = id;
    else next.splice(index, 1);
    onChange(next);
  };
  return (
    <div className="grid min-w-0 gap-3 rounded-lg border border-border/70 bg-secondary/15 p-3 sm:col-span-2 sm:grid-cols-2">
      <div className={enabled ? "" : "sm:col-span-2"}>
        <div className="flex items-center gap-3">
          <Switch id="muse-backup-enabled" checked={enabled} onCheckedChange={onEnabledChange} />
          <Label htmlFor="muse-backup-enabled">{t(sticky ? "museRegister.autoRotateSticky" : "museRegister.autoRotateProxy")}</Label>
        </div>
        <p className="mt-1.5 text-xs leading-5 text-muted-foreground">
          {t("museRegister.probeHelp")} {enabled && t(sticky ? "museRegister.stickySidHint" : "museRegister.autoRotateProxyHelp")}
        </p>
      </div>
      {enabled && (
        <div className="min-w-0 space-y-2">
          {ids.map((id, i) => (
            <div key={id} className="flex items-center gap-2">
              <span className="text-xs tabular-nums text-muted-foreground">{i + 1}</span>
              <div className="min-w-0 flex-1">
                <ProxyProfilePicker id={`muse-backup-${id}`} usage="task" value={id}
                  emptyLabel={t("museRegister.removeBackup")} disabledIds={[primary, ...ids.filter((v) => v !== id)]}
                  onChange={(next) => select(i, next)} onCreate={() => setCreating(i)} />
              </div>
              <Button type="button" size="icon" variant="ghost" className="size-7" aria-label={t("museRegister.removeBackup") + " " + (i + 1)}
                onClick={() => select(i, "")}><X /></Button>
            </div>
          ))}
          {ids.length < maxBackupProxies && (
            <ProxyProfilePicker id="muse-add-backup" usage="task" value="" disabledIds={[primary, ...ids]}
              emptyLabel={t(ids.length ? "museRegister.addBackup" : sticky ? "museRegister.optionalBackup" : "museRegister.selectBackup")}
              onChange={(next) => select(ids.length, next)} onCreate={() => setCreating(ids.length)} />
          )}
        </div>
      )}
      {creating !== null && <EgressProxyProfiles open startCreating
        onOpenChange={(open) => { if (!open) setCreating(null); }}
        onCreated={(profile) => { select(creating, profile.id); setCreating(null); }} />}
    </div>
  );
}

export function RebindEgressNode({ value, onChange }: { value: string; onChange: (id: string) => void }) {
  const { t } = useTranslation();
  const egress = useQuery({ queryKey: ["egress-nodes", "muse"], queryFn: () => listEgressNodes({ scope: "muse", pageSize: 100 }) });
  return (
    <div className="space-y-1.5">
      <Label htmlFor="muse-rebind-egress">{t("museRegister.egressNode")}</Label>
      <Select value={value || "auto"} onValueChange={(id) => onChange(id === "auto" ? "" : id)}>
        <SelectTrigger id="muse-rebind-egress"><SelectValue /></SelectTrigger>
        <SelectContent>
          <SelectItem value="auto">{t("museRegister.accountEgress")}</SelectItem>
          {egress.data?.items.map((node) => (
            <SelectItem key={node.id} value={node.id}>{node.name}{node.exitIp ? ` · ${node.exitIp}` : ""}</SelectItem>
          ))}
        </SelectContent>
      </Select>
    </div>
  );
}
