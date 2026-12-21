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
import { getRecentTasks, type RecentTask } from "./muse-register-api";

export function AccountPicker({ value, onChange }: { value: string; onChange: (value: string) => void }) {
  const { t } = useTranslation();
  const [open, setOpen] = useState(false);
  const [search, setSearch] = useState("");
  const [page, setPage] = useState(1);
  const [selected, setSelected] = useState<{ id: string; label: string }>();
  const query = useDebouncedValue(search.trim());
  const pageSize = 20;
  const accounts = useQuery({
    queryKey: ["accounts", "muse", "rebind", page, query],
    queryFn: () => listAccounts({ provider: "muse", search: query, page, pageSize }),
    enabled: open, gcTime: 0,
  });
  const pages = Math.max(1, Math.ceil((accounts.data?.total ?? 0) / pageSize));
  return (
    <Popover open={open} onOpenChange={setOpen}>
      <PopoverTrigger asChild>
        <Button id="muse-rebind-account" type="button" role="combobox" aria-expanded={open} variant="outline"
          className="w-full min-w-0 justify-between rounded-md border-0 bg-secondary/55 px-3 font-normal">
          <span className="truncate">{selected?.id === value ? selected.label : value ? `${t("museRegister.savedAccountId")} · ${value}` : t("museRegister.rebindAccountPlaceholder")}</span>
          <ChevronsUpDown className="shrink-0 text-muted-foreground" />
        </Button>
      </PopoverTrigger>
      <PopoverContent align="start" className="max-h-[var(--radix-popover-content-available-height)] w-[var(--radix-popover-trigger-width)] overflow-y-auto p-2">
        <div className="relative">
          <Search className="pointer-events-none absolute top-2 left-2 size-4 text-muted-foreground" />
          <Input type="search" autoComplete="off" className="h-8 pl-8" placeholder={t("museRegister.searchAccount")}
            aria-label={t("museRegister.searchAccount")} value={search} onChange={(event) => { setSearch(event.target.value); setPage(1); }} />
        </div>
        <div className="my-1 max-h-56 overflow-auto" role="listbox" aria-label={t("museRegister.rebindAccount")}>
          {accounts.isPending || query !== search.trim() ? <Spinner className="mx-auto my-3" />
            : accounts.isError ? <Button variant="ghost" onClick={() => void accounts.refetch()}>{t("common.retry")}</Button>
            : !accounts.data.items.length ? <p className="p-3 text-center text-sm text-muted-foreground">{t("common.noData")}</p>
            : accounts.data.items.map((item) => {
              const label = `${item.email || item.name} · ${item.id}`;
              return <button type="button" key={item.id} role="option" aria-selected={value === item.id}
                className="flex w-full items-center justify-between gap-2 rounded-md px-2 py-2 text-left text-sm hover:bg-accent aria-selected:bg-accent"
                onClick={() => { onChange(item.id); setSelected({ id: item.id, label }); setOpen(false); }}>
                <span className="truncate">{label}</span>{value === item.id && <Check className="size-4" />}
              </button>;
            })}
        </div>
        {pages > 1 && <div className="flex items-center gap-1 border-t pt-1 text-xs">
          <span className="mr-auto">{t("common.pageOf", { page, pages })}</span>
          <Button size="icon" variant="ghost" aria-label={t("common.previousPage")} disabled={page <= 1} onClick={() => setPage(page - 1)}><ChevronLeft /></Button>
          <Button size="icon" variant="ghost" aria-label={t("common.nextPage")} disabled={page >= pages} onClick={() => setPage(page + 1)}><ChevronRight /></Button>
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
