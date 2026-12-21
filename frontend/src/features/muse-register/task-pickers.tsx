import { useQuery } from "@tanstack/react-query";
import { Check, ChevronLeft, ChevronRight, ChevronsUpDown, History, Search } from "lucide-react";
import { useState } from "react";
import { useTranslation } from "react-i18next";

import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover";
import { Spinner } from "@/components/ui/spinner";
import { listAccounts } from "@/features/accounts/accounts-api";
import { useDebouncedValue } from "@/shared/hooks/use-debounced-value";
import { availableGmailQuery } from "./queries";
import { getRecentTasks, type RecentTask } from "./muse-register-api";

type PickerProps = { value: string; onChange: (value: string) => void };
type Choice = { id: string; label: string };

function usePicker() {
  const [open, setOpen] = useState(false);
  const [search, setSearch] = useState("");
  const [page, setPage] = useState(1);
  const query = useDebouncedValue(search.trim());
  const searching = query !== search.trim();
  return { open, setOpen, search, setSearch, page, setPage, query, searching, enabled: open && !searching };
}

export function AccountPicker({ value, onChange }: PickerProps) {
  const { t } = useTranslation();
  const picker = usePicker();
  const [selected, setSelected] = useState<Choice>();
  const { page, query, enabled } = picker;
  const accounts = useQuery({
    queryKey: ["accounts", "muse", "rebind", page, query],
    queryFn: () => listAccounts({ provider: "muse", search: query, page, pageSize: 20 }),
    enabled, gcTime: 0,
  });
  const choices = accounts.data?.items.map((item) => ({ id: item.id, label: `${item.email || item.name} · ${item.id}` })) ?? [];
  return <PagedPicker picker={picker} result={accounts} id="muse-rebind-account" value={value} choices={choices}
    label={selected?.id === value ? selected.label : value ? `${t("museRegister.savedAccountId")} · ${value}` : t("museRegister.rebindAccountPlaceholder")}
    title={t("museRegister.rebindAccount")} placeholder={t("museRegister.searchAccount")}
    onSelect={(choice) => { setSelected(choice); onChange(choice.id); }} />;
}

export function GmailPicker({ value, onChange, label, disabled }: PickerProps & { label: string; disabled: boolean }) {
  const { t } = useTranslation();
  const picker = usePicker();
  const addresses = useQuery({ ...availableGmailQuery(picker.page, picker.query), enabled: picker.enabled, staleTime: 5_000 });
  const choices = addresses.data?.items.map((item) => ({ id: String(item.id), label: item.email })) ?? [];
  if (!picker.query) choices.unshift({ id: "auto", label: t("museRegister.autoAddress") });
  return <PagedPicker picker={picker} result={addresses} id="muse-reg-gmail" value={value} choices={choices}
    label={label} disabled={disabled} title={t("museRegister.gmailAddress")} placeholder={t("museRegister.searchEmail")}
    onSelect={(choice) => { onChange(choice.id); picker.setSearch(""); picker.setPage(1); }} />;
}

function PagedPicker({ picker, result, id, value, choices, label, title, placeholder, disabled, onSelect }: {
  picker: ReturnType<typeof usePicker>;
  result: { data?: { total: number; pageSize: number }; isPending: boolean; isError: boolean; refetch: () => Promise<unknown> };
  id: string; value: string; choices: Choice[]; label: string; title: string; placeholder: string;
  disabled?: boolean; onSelect: (choice: Choice) => void;
}) {
  const { t } = useTranslation();
  const { open, setOpen, page, setPage, search, setSearch, searching } = picker;
  const pages = result.data ? Math.max(1, Math.ceil(result.data.total / result.data.pageSize)) : 1;
  return (
    <Popover open={open} onOpenChange={setOpen}>
      <PopoverTrigger asChild>
        <Button id={id} type="button" role="combobox" aria-expanded={open} variant="outline" disabled={disabled}
          className="w-full min-w-0 justify-between rounded-md border-0 bg-secondary/55 px-3 font-normal">
          <span className="truncate">{label}</span>
          <ChevronsUpDown className="shrink-0 text-muted-foreground" />
        </Button>
      </PopoverTrigger>
      <PopoverContent align="start" className="max-h-[var(--radix-popover-content-available-height)] w-[var(--radix-popover-trigger-width)] overflow-y-auto p-2">
        <div className="relative">
          <Search className="pointer-events-none absolute top-2 left-2 size-4 text-muted-foreground" />
          <Input type="search" autoComplete="off" className="h-8 pl-8" placeholder={placeholder}
            aria-label={placeholder} value={search} onChange={(event) => { setSearch(event.target.value); setPage(1); }} />
        </div>
        <div key={page} className="my-1 max-h-56 overflow-auto" role="listbox" aria-label={title}>
          {result.isPending || searching ? <Spinner className="mx-auto my-3" />
            : result.isError ? <Button variant="ghost" onClick={() => void result.refetch()}>{t("common.retry")}</Button>
            : !choices.length ? <p className="p-3 text-center text-sm text-muted-foreground">{t("common.noData")}</p>
            : choices.map((item) => (
              <button type="button" key={item.id} role="option" aria-selected={value === item.id}
                className="flex w-full items-center justify-between gap-2 rounded-md px-2 py-2 text-left text-sm hover:bg-accent aria-selected:bg-accent"
                onClick={() => { onSelect(item); setOpen(false); }}>
                <span className="truncate">{item.label}</span>{value === item.id && <Check className="size-4" />}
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

export function RecentTasks({ onSelect, disabled }: { onSelect: (task: RecentTask) => void; disabled: boolean }) {
  const { t } = useTranslation();
  const [open, setOpen] = useState(false);
  const tasks = useQuery({ queryKey: ["muse-recent"], queryFn: getRecentTasks, enabled: open, staleTime: 0, gcTime: 0 });
  return (
    <Popover open={open} onOpenChange={setOpen}>
      <PopoverTrigger asChild>
        <Button type="button" size="sm" variant="outline" disabled={disabled}><History />{t("museRegister.recent")}</Button>
      </PopoverTrigger>
      <PopoverContent align="end" className="max-h-80 w-[min(24rem,90vw)] overflow-y-auto p-2">
        {tasks.isFetching ? <Spinner className="mx-auto my-2" /> : tasks.isError ? <Button variant="ghost" onClick={() => void tasks.refetch()}>{t("common.retry")}</Button>
          : !tasks.data?.items.length ? <p className="p-3 text-center text-sm text-muted-foreground">{t("common.noData")}</p>
          : tasks.data.items.map((task) => (
            <button type="button" key={task.id} className="flex w-full items-center gap-2 rounded-md px-2 py-2 text-left text-xs hover:bg-accent"
              onClick={() => { setOpen(false); onSelect(task); }}>
              <span>{t(task.type === "batch" ? "museRegister.modeBatch" : task.type === "rebind" ? "museRegister.modeRebind" : "museRegister.modeRegister")}</span>
              <span className="text-muted-foreground">{new Date(task.createdAt).toLocaleString()}</span>
              <span className="ml-auto">{t(task.finished ? "museRegister.ended" : "museRegister.states.running")}</span>
            </button>
          ))}
      </PopoverContent>
    </Popover>
  );
}
