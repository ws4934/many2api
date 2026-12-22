import { useQuery } from "@tanstack/react-query";
import { Check, ChevronLeft, ChevronRight, ChevronsUpDown, History, Search } from "lucide-react";
import { useState, type ReactNode } from "react";
import { useTranslation } from "react-i18next";

import { Button } from "@/components/ui/button";
import { Label } from "@/components/ui/label";
import { Input } from "@/components/ui/input";
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover";
import { Spinner } from "@/components/ui/spinner";
import { listAccounts } from "@/features/accounts/accounts-api";
import { useDebouncedValue } from "@/shared/hooks/use-debounced-value";
import { MailboxStatus } from "./mailbox-status";
import { availableGmailQuery, gmailPoolQuery } from "./queries";
import { emailPoolPage, getRecentTasks, type MuseEmailPoolEntryDTO, type RecentTask } from "./muse-register-api";

type PickerProps = { value: string; onChange: (value: string) => void };
type Choice = { id: string; label: string; badge?: ReactNode };

function usePicker() {
  const [open, setOpen] = useState(false);
  const [search, setSearch] = useState("");
  const [page, setPage] = useState(1);
  const query = useDebouncedValue(search.trim());
  const searching = query !== search.trim();
  return { open, setOpen, search, setSearch, page, setPage, query, searching, enabled: open && !searching };
}

export function AccountPicker({ value, label, onChange }: PickerProps & { label?: string }) {
  const { t } = useTranslation();
  const picker = usePicker();
  const { page, query, enabled } = picker;
  const accounts = useQuery({
    queryKey: ["accounts", "muse", "rebind", page, query],
    queryFn: () => listAccounts({ provider: "muse", search: query, page, pageSize: 20 }),
    enabled, gcTime: 0,
  });
  const choices = accounts.data?.items.map((item) => ({ id: item.id, label: `${item.email || item.name} · ${item.id}` })) ?? [];
  return <PagedPicker picker={picker} result={accounts} id="muse-rebind-account" value={value} choices={choices}
    label={label || t("museRegister.rebindAccountPlaceholder")}
    title={t("museRegister.rebindAccount")} placeholder={t("museRegister.searchAccount")}
    onSelect={(choice) => onChange(choice.id)} />;
}

export function DomainLoginPicker({ value, onChange, disabled }: PickerProps & { disabled: boolean }) {
  const { t } = useTranslation();
  const picker = usePicker();
  const [typing, setTyping] = useState(false);
  const { page, query } = picker;
  const addresses = useQuery({
    queryKey: ["muse-email-pool", "domain", page, query],
    queryFn: ({ signal }) => emailPoolPage("domain", page, 20, query, signal, "domain-login"),
    enabled: picker.enabled, gcTime: 0, retry: false,
  });
  const choices = addresses.data?.items.map((item) => ({
    id: item.email, label: item.email, badge: <MailboxStatus entry={item} />,
  })) ?? [];
  const title = t("museRegister.loginEmail");
  return <div className="min-w-0 space-y-1.5 sm:col-span-2">
    <div className="flex items-center justify-between gap-2">
      <Label htmlFor="muse-domain-login">{title}</Label>
      <Button type="button" variant="link" className="h-auto px-0 text-xs" onClick={() => setTyping(!typing)}>
        {t(typing ? "museRegister.chooseDomain" : "museRegister.typeDomain")}
      </Button>
    </div>
    {typing ? <Input id="muse-domain-login" type="email" autoComplete="off" spellCheck={false} maxLength={254}
      value={value} onChange={(event) => onChange(event.target.value)} placeholder="name@example.com" /> :
      <PagedPicker picker={picker} result={addresses} id="muse-domain-login" value={value} choices={choices}
        disabled={disabled} label={value || t("museRegister.chooseDomain")} title={title}
        onOpen={() => { picker.setPage(1); picker.setSearch(""); }}
        placeholder={t("museRegister.searchEmail")} onSelect={(choice) => onChange(choice.id)} />}
  </div>;
}

export function GmailPicker({ value, onChange, label, disabled, selected, preferReview }: PickerProps & {
  label: string; disabled: boolean; selected?: MuseEmailPoolEntryDTO; preferReview: boolean;
}) {
  const { t } = useTranslation();
  const picker = usePicker();
  const [filter, setFilter] = useState<"available" | "login" | "waitlist">();
  const current = filter ?? (preferReview ? "login" : "available");
  const registration = current === "available";
  const addresses = useQuery({ ...availableGmailQuery(picker.page, picker.query), enabled: picker.enabled && registration });
  const reviews = useQuery({ ...gmailPoolQuery(picker.page, 20, picker.query, current), enabled: picker.enabled && !registration });
  const choices: Choice[] = registration
    ? addresses.data?.items.map((item) => ({ id: String(item.id), label: item.email, badge: <MailboxStatus /> })) ?? []
    : reviews.data?.items.filter((item) => item.canLogin).map((item) => ({
        id: `review:${item.id}`, label: item.email, badge: <MailboxStatus entry={item} />,
      })) ?? [];
  if (registration && !picker.query && picker.page === 1 && addresses.data?.total) {
    choices.unshift({ id: "auto", label: t("museRegister.poolAuto", { count: addresses.data.total }) });
  }
  const toolbar = (
    <div role="group" aria-label={t("museRegister.filterStatus")} className="mb-2 flex gap-1 rounded-lg bg-muted p-1">
      {(["available", "login", "waitlist"] as const).map((key) => (
        <button type="button" key={key} aria-pressed={current === key}
          className="flex-1 rounded-md px-1 py-1.5 text-xs font-medium text-muted-foreground hover:text-foreground aria-pressed:bg-background aria-pressed:text-foreground aria-pressed:shadow-sm"
          onClick={() => { setFilter(key); picker.setPage(1); }}>
          {t(`museRegister.poolFilters.${key}`)}
        </button>
      ))}
    </div>
  );
  const resetPicker = () => {
    setFilter(undefined);
    picker.setSearch("");
    picker.setPage(1);
  };
  return <PagedPicker picker={picker} onOpen={resetPicker} result={registration ? addresses : reviews} id="muse-reg-gmail" value={value} choices={choices}
    label={label} toolbar={toolbar} badge={selected && <MailboxStatus entry={selected} />} disabled={disabled}
    title={t("museRegister.gmailAddress")} placeholder={t("museRegister.searchEmail")}
    onSelect={(choice) => onChange(choice.id)} />;
}

function PagedPicker({ picker, result, id, value, choices, label, title, placeholder, disabled, toolbar, badge, onOpen, onSelect }: {
  picker: ReturnType<typeof usePicker>;
  result: { data?: { total: number; pageSize: number }; isPending: boolean; isError: boolean; refetch: () => Promise<unknown> };
  id: string; value: string; choices: Choice[]; label: string; title: string; placeholder: string;
  toolbar?: ReactNode; badge?: ReactNode; disabled?: boolean; onOpen?: () => void; onSelect: (choice: Choice) => void;
}) {
  const { t } = useTranslation();
  const { open, setOpen, page, setPage, search, setSearch, searching } = picker;
  const pages = result.data ? Math.max(1, Math.ceil(result.data.total / result.data.pageSize)) : 1;
  return (
    <Popover open={open} onOpenChange={(next) => { if (next) onOpen?.(); setOpen(next); }}>
      <PopoverTrigger asChild>
        <Button id={id} type="button" role="combobox" aria-expanded={open} variant="outline" disabled={disabled}
          className="w-full min-w-0 justify-between rounded-md border-0 bg-secondary/55 px-3 font-normal">
          <span className="min-w-0 flex-1 truncate text-left" title={label}>{label}</span>{badge}
          <ChevronsUpDown className="shrink-0 text-muted-foreground" />
        </Button>
      </PopoverTrigger>
      <PopoverContent align="start" className={`max-h-[var(--radix-popover-content-available-height)] w-[var(--radix-popover-trigger-width)] overflow-y-auto p-2 ${toolbar ? "min-w-[min(22rem,90vw)]" : ""}`}>
        <div className="relative">
          <Search className="pointer-events-none absolute top-2 left-2 size-4 text-muted-foreground" />
          <Input type="search" autoComplete="off" className="h-8 pl-8" placeholder={placeholder}
            aria-label={placeholder} value={search} onChange={(event) => { setSearch(event.target.value); setPage(1); }} />
        </div>
        {toolbar && <div className="mt-2">{toolbar}</div>}
        <div key={page} className="my-1 max-h-56 overflow-auto" role="listbox" aria-label={title}>
          {result.isPending || searching ? <Spinner className="mx-auto my-3" />
            : result.isError ? <Button variant="ghost" onClick={() => void result.refetch()}>{t("common.retry")}</Button>
            : !choices.length ? <p className="p-3 text-center text-sm text-muted-foreground">{t("common.noData")}</p>
            : choices.map((item) => (
              <button type="button" key={item.id} role="option" aria-selected={value === item.id}
                className="flex w-full items-center justify-between gap-2 rounded-md px-2 py-2 text-left text-sm hover:bg-accent aria-selected:bg-accent"
                onClick={() => { onSelect(item); setOpen(false); }}>
                <span className={toolbar ? "min-w-0 flex-1 break-all" : "truncate"}>{item.label}</span>
                {item.badge}{value === item.id && <Check className="size-4 shrink-0" />}
              </button>
            ))}
        </div>
        {(pages > 1 || page > 1) && !searching && <div className="flex items-center gap-1 border-t pt-1 text-xs">
          <span className="mr-auto">{result.data && t("common.pageOf", { page, pages })}</span>
          <Button type="button" size="icon" variant="ghost" aria-label={t("common.previousPage")} disabled={page <= 1} onClick={() => setPage(page - 1)}><ChevronLeft /></Button>
          <Button type="button" size="icon" variant="ghost" aria-label={t("common.nextPage")} disabled={page >= pages} onClick={() => setPage(page + 1)}><ChevronRight /></Button>
        </div>}
      </PopoverContent>
    </Popover>
  );
}

export function RecentTasks({ onSelect, disabled }: { onSelect: (task: RecentTask) => void; disabled: (type: RecentTask["type"]) => boolean }) {
  const { t } = useTranslation();
  const [open, setOpen] = useState(false);
  const tasks = useQuery({ queryKey: ["muse-recent"], queryFn: getRecentTasks, enabled: open, staleTime: 0, gcTime: 0 });
  return (
    <Popover open={open} onOpenChange={setOpen}>
      <PopoverTrigger asChild>
        <Button type="button" size="sm" variant="outline"><History />{t("museRegister.recent")}</Button>
      </PopoverTrigger>
      <PopoverContent align="end" className="max-h-80 w-[min(24rem,90vw)] overflow-y-auto p-2">
        {tasks.isFetching ? <Spinner className="mx-auto my-2" /> : tasks.isError ? <Button variant="ghost" onClick={() => void tasks.refetch()}>{t("common.retry")}</Button>
          : !tasks.data?.items.length ? <p className="p-3 text-center text-sm text-muted-foreground">{t("common.noData")}</p>
          : tasks.data.items.map((task) => (
            <button type="button" key={task.id} disabled={disabled(task.type)} className="flex w-full items-center gap-2 rounded-md px-2 py-2 text-left text-xs hover:bg-accent disabled:opacity-50"
              onClick={() => { setOpen(false); onSelect(task); }}>
              <span>{t(task.type === "batch" ? "museRegister.modeBatch" : task.type === "login" ? "museRegister.modeLogin" : task.type === "rebind" ? "museRegister.modeRebind" : "museRegister.modeRegister")}</span>
              <span className="text-muted-foreground">{new Date(task.createdAt).toLocaleString()}</span>
              <span className="ml-auto">{t(task.finished ? "museRegister.ended" : "museRegister.states.running")}</span>
            </button>
          ))}
      </PopoverContent>
    </Popover>
  );
}
