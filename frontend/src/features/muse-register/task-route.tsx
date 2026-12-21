import { useQuery } from "@tanstack/react-query";
import { useState } from "react";
import { useTranslation } from "react-i18next";
import { Button } from "@/components/ui/button";
import { Label } from "@/components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { EgressProxyProfiles, ProxyProfilePicker } from "@/features/settings/egress-proxy-profiles";
import { listEgressNodes } from "@/features/settings/settings-api";

export function RegistrationProxy({ value, onChange }: { value: string; onChange: (id: string) => void }) {
  const { t } = useTranslation();
  const [library, setLibrary] = useState<"create" | "manage" | null>(null);
  return (
    <div className="min-w-0 space-y-1.5">
      <div className="flex items-center justify-between gap-2">
        <Label htmlFor="muse-reg-proxy">{t("museRegister.proxy")}</Label>
        <Button type="button" variant="link" className="h-auto px-0 text-xs" onClick={() => setLibrary("manage")}>
          {t("egressProxyProfiles.libraryTitle")}
        </Button>
      </div>
      <ProxyProfilePicker id="muse-reg-proxy" usage="task" emptyLabel={t("museRegister.direct")} value={value}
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
