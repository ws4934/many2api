import { useMutation } from "@tanstack/react-query";
import { useRef, type ReactNode } from "react";
import { Controller, type Control, type ControllerRenderProps, type FieldPathByValue } from "react-hook-form";
import { useTranslation } from "react-i18next";
import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Switch } from "@/components/ui/switch";
import { Spinner } from "@/components/ui/spinner";
import { cn } from "@/shared/lib/cn";
import { formatDuration } from "@/shared/lib/format";
import { MAX_ROUTING_ATTEMPTS, UNLIMITED_ROUTING_ATTEMPTS, type ByteSizeUnit, type DurationUnit, type SettingsForm } from "./settings-model";

// ServiceTestButton tests the sidecar address in the box, saved or not, through the gateway.
export function ServiceTestButton({ address, test: run, label, passedKey }: { address?: string; test: (address: string) => Promise<{ latencyMs: number }>; label: string; passedKey: string }) {
  const { t } = useTranslation();
  const test = useMutation({
    mutationFn: run,
    onSuccess: (result) => toast.success(t(passedKey, { duration: formatDuration(result.latencyMs) })),
    onError: (error) => toast.error(error instanceof Error ? error.message : t("errors.generic")),
  });
  const value = (address ?? "").trim();
  return (
    <Button type="button" variant="secondary" size="sm" className="shrink-0" disabled={value === "" || test.isPending} onClick={() => test.mutate(value)}>
      {test.isPending ? <Spinner /> : null}{label}
    </Button>
  );
}

type UnitProps<U extends string> = {
  id: string;
  value?: { value: number; unit: U };
  onChange: (value: { value: number; unit: U }) => void;
  disabled?: boolean;
};

function UnitInput<U extends string>({ id, value, onChange, disabled, units, label }: UnitProps<U> & {
  units: readonly [U, string][];
  label: string;
}) {
  const unit = value?.unit ?? units[0][0];
  function changeUnit(next: string) {
    const selected = units.find(([key]) => key === next);
    if (selected) onChange({ value: value?.value ?? 1, unit: selected[0] });
  }

  return (
    <div className="flex min-w-0">
      <Input id={id} type="number" min="0.001" step="any" disabled={disabled} className="min-w-0 rounded-r-none"
        value={Number.isFinite(value?.value) ? value?.value : ""}
        onChange={(event) => onChange({ value: event.currentTarget.valueAsNumber, unit })} />
      <Select value={unit} disabled={disabled} onValueChange={changeUnit}>
        <SelectTrigger className="w-24 shrink-0 rounded-l-none bg-secondary/55" aria-label={label}>
          <SelectValue />
        </SelectTrigger>
        <SelectContent>
          {units.map(([key, name]) => <SelectItem key={key} value={key}>{name}</SelectItem>)}
        </SelectContent>
      </Select>
    </div>
  );
}

export function ByteSizeInput(props: UnitProps<ByteSizeUnit>) {
  const { t } = useTranslation();
  return <UnitInput {...props} label={t("settings.media.sizeUnit")} units={[["MiB", "MiB"], ["GiB", "GiB"]]} />;
}

export function DurationInput(props: UnitProps<DurationUnit>) {
  const { t } = useTranslation();
  return <UnitInput {...props} label={t("settings.durationUnit")} units={[
    ["s", t("settings.units.seconds")], ["m", t("settings.units.minutes")],
    ["h", t("settings.units.hours")], ["d", t("settings.units.days")],
  ]} />;
}

export function AttemptsInput({ id, field, onUnlimited }: {
  id: string;
  field: ControllerRenderProps<SettingsForm, "routing.maxAttempts" | "routing.videoMaxAttempts">;
  onUnlimited?: () => void;
}) {
  const { t } = useTranslation();
  const lastLimit = useRef(3);
  const unlimited = field.value === UNLIMITED_ROUTING_ATTEMPTS;
  const label = t("settingsRoutingAttempts.unlimited");

  function toggle(checked: boolean) {
    if (!checked) return field.onChange(lastLimit.current);
    if (field.value > 0 && field.value <= MAX_ROUTING_ATTEMPTS) lastLimit.current = field.value;
    if (onUnlimited) onUnlimited();
    else field.onChange(UNLIMITED_ROUTING_ATTEMPTS);
  }

  return (
    <div className="flex h-9 items-center gap-3">
      <Input {...field} id={id} type="number" min={1} max={MAX_ROUTING_ATTEMPTS} disabled={unlimited}
        className="min-w-0" value={unlimited || !Number.isFinite(field.value) ? "" : field.value}
        placeholder={unlimited ? label : undefined} onChange={(event) => field.onChange(event.currentTarget.valueAsNumber)} />
      <label className="flex shrink-0 items-center gap-2 text-xs text-muted-foreground">
        {label}<Switch id={id + "-unlimited"} checked={unlimited} onCheckedChange={toggle} />
      </label>
    </div>
  );
}

export function SettingsSection({ title, action, children }: { title: string; action?: ReactNode; children: ReactNode }) {
  return (
    <section className="@container min-w-0 rounded-xl border bg-background px-4 sm:px-5">
      <div className="flex min-h-14 flex-wrap items-center justify-between gap-2 border-b py-3">
        <h2 className="text-[15px] font-semibold tracking-tight">{title}</h2>
        {action}
      </div>
      {children}
    </section>
  );
}

type FieldProps = {
  controlId: string;
  label: string;
  badge?: string;
  description?: string;
  error?: object | string;
  toggle?: boolean;
  children: ReactNode;
};

export function SettingsSwitch({ control, name, ...props }: Pick<FieldProps, "controlId" | "label" | "description"> & {
  name: FieldPathByValue<SettingsForm, boolean>;
  control: Control<SettingsForm>;
}) {
  return (
    <SettingsField {...props} toggle>
      <Controller control={control} name={name} render={({ field }) => (
        <Switch id={props.controlId} ref={field.ref} checked={field.value ?? false} onCheckedChange={field.onChange} />
      )} />
    </SettingsField>
  );
}

export function SettingsField({ controlId, label, badge, description, error, toggle, children }: FieldProps) {
  const { t } = useTranslation();
  return (
    <div data-invalid={error ? true : undefined} className={cn(
      "grid min-w-0 gap-2.5 border-b border-border/60 py-4 last:border-b-0 @lg:gap-6",
      toggle ? "grid-cols-[minmax(0,1fr)_auto] items-center" : "@lg:grid-cols-[minmax(0,1.15fr)_minmax(0,1fr)] @lg:items-center",
    )}>
      <div className="min-w-0">
        <div className="flex flex-wrap items-center gap-2">
          <Label htmlFor={controlId} className="text-[13px] leading-5 font-medium text-foreground">{label}</Label>
          {badge && <Badge variant="secondary">{badge}</Badge>}
        </div>
        {description && <p className="mt-1 max-w-xl text-xs leading-5 break-words text-muted-foreground">{description}</p>}
        {error && <p role="alert" className="mt-1 text-xs text-destructive">{typeof error === "string" ? error : t("settings.invalidValue")}</p>}
      </div>
      <div className={cn("min-w-0 [&_input]:text-[13px] [&_input]:focus-visible:ring-foreground/40", toggle && "flex items-center")}>
        {children}
      </div>
    </div>
  );
}
