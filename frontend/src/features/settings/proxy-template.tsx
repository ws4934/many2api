import { useTranslation } from "react-i18next";

import { badgeVariants } from "@/components/ui/badge";
import { Checkbox } from "@/components/ui/checkbox";
import { Label } from "@/components/ui/label";
import type { proxyTemplateState } from "./settings-model";

export function ProxyTypeBadge({ sticky }: { sticky?: boolean }) {
  const { t } = useTranslation();
  return (
    <span className={badgeVariants({ variant: sticky ? "default" : "secondary", className: "shrink-0 whitespace-nowrap" })}>
      {t(sticky ? "egressProxyProfiles.template" : "egressProxyProfiles.standard")}
    </span>
  );
}

export function ProxyTemplateField({ id, state, onChange }: {
  id: string; state: ReturnType<typeof proxyTemplateState>; onChange: (value: boolean | undefined) => void;
}) {
  const { t } = useTranslation();
  const { checked, detected, issue, tunnel } = state;
  const hint = issue ?? (tunnel ? "unsupportedTemplate" : checked ? "templateHint" : "templateHelp");
  return (
    <div className="space-y-1.5 rounded-md bg-muted/45 px-3 py-2.5">
      <div className="flex items-center gap-2">
        <Checkbox id={id} checked={checked} disabled={tunnel && !checked} aria-describedby={id + "-hint"}
          onCheckedChange={(value) => {
            const next = value === true;
            onChange(next === Boolean(detected) ? undefined : next);
          }} />
        <Label htmlFor={id} className="flex-1">{t("egressProxyProfiles.useTemplate")}</Label>
        {detected !== undefined && !issue && <ProxyTypeBadge sticky={detected} />}
      </div>
      <p id={id + "-hint"} aria-live="polite" className={`pl-6 text-xs leading-5 ${issue ? "text-destructive" : "text-muted-foreground"}`}>
        {t("egressProxyProfiles." + hint)}
      </p>
    </div>
  );
}
