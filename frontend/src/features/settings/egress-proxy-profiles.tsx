import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { Activity, ArrowLeft, Check, CircleAlert, CircleCheck, ChevronLeft, ChevronRight, ChevronsUpDown, Eye, EyeOff, MoreHorizontal, Pencil, Plus, Search, Trash2 } from "lucide-react";
import { useEffect, useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import { toast } from "sonner";

import { AlertDialog, AlertDialogAction, AlertDialogCancel, AlertDialogContent, AlertDialogDescription, AlertDialogFooter, AlertDialogHeader, AlertDialogTitle } from "@/components/ui/alert-dialog";
import { Button } from "@/components/ui/button";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { DropdownMenu, DropdownMenuContent, DropdownMenuItem, DropdownMenuSeparator, DropdownMenuTrigger } from "@/components/ui/dropdown-menu";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover";
import { Spinner } from "@/components/ui/spinner";
import { Table, TableActionCell, TableActionHead, TableBody, TableCell, TableHead, TableHeader, TableRow } from "@/components/ui/table";
import { createEgressProxyProfile, deleteEgressProxyProfile, getEgressProxyProfileURL, listEgressProxyProfiles, selectedProxyQuery, testEgressProxyProfile, updateEgressProxyProfile, type ProfileProbe, type EgressProxyProfileDTO } from "@/features/settings/settings-api";
import { ConnectionPhases } from "@/shared/components/connection-phases";
import { ErrorState, TableLoadingRow } from "@/shared/components/data-state";
import { Pagination } from "@/shared/components/pagination";
import { useDebouncedValue } from "@/shared/hooks/use-debounced-value";
import { cn } from "@/shared/lib/cn";
import { ProxyTemplateField, ProxyTypeBadge } from "./proxy-template";
import { proxyTemplateState } from "./settings-model";

type ProfileForm = { name: string; proxyURL: string; template?: boolean };
const emptyForm: ProfileForm = { name: "", proxyURL: "" };

export function EgressProxyProfiles({ open, onOpenChange, startCreating = false, onCreated }: { open: boolean; onOpenChange: (open: boolean) => void; startCreating?: boolean; onCreated?: (profile: EgressProxyProfileDTO) => void }) {
  const { t } = useTranslation();
  const queryClient = useQueryClient();
  const [editing, setEditing] = useState<EgressProxyProfileDTO | null | undefined>(startCreating ? null : undefined);
  const [deleting, setDeleting] = useState<EgressProxyProfileDTO | undefined>();
  const [form, setForm] = useState<ProfileForm>(emptyForm);
  const template = proxyTemplateState(form.proxyURL, editing?.sticky, form.template);
  const canSave = !template.issue && !!form.name.trim() && (!!editing || !!form.proxyURL.trim());
  const [proxyVisible, setProxyVisible] = useState(false);
  const [revealedProxyURL, setRevealedProxyURL] = useState("");
  const [page, setPage] = useState(1);
  const [pageSize, setPageSize] = useState(20);
  const [search, setSearch] = useState("");
  const debouncedSearch = useDebouncedValue(search);
  const query = useQuery({
    queryKey: ["egress-proxy-profiles", "page", page, pageSize, debouncedSearch],
    queryFn: () => listEgressProxyProfiles({ page, pageSize, search: debouncedSearch }),
    enabled: open && editing === undefined,
  });

  const save = useMutation({
    mutationFn: () => {
      const proxyURL = form.proxyURL.trim();
      const input = { name: form.name.trim(), proxyURL: proxyURL && proxyURL !== revealedProxyURL ? proxyURL : undefined };
      return editing ? updateEgressProxyProfile(editing.id, input) : createEgressProxyProfile({ ...input, proxyURL });
    },
    onSuccess: (profile) => {
      const created = editing === null;
      void queryClient.invalidateQueries({ queryKey: ["egress-proxy-profiles"] });
      void queryClient.invalidateQueries({ queryKey: ["egress-nodes"] });
      queryClient.setQueryData(selectedProxyQuery(profile.id).queryKey, profile);
      setForm(emptyForm);
      setRevealedProxyURL("");
      setEditing(undefined);
      toast.success(t("egressProxyProfiles.saved"));
      if (created) onCreated?.(profile);
    },
    onError: (error) => toast.error(error instanceof Error ? error.message : t("settings.egress.operationFailed")),
  });
  const reveal = useMutation({
    gcTime: 0, retry: false,
    mutationFn: () => {
      if (!editing) throw new Error(t("egressProxyProfiles.revealUnavailable"));
      return getEgressProxyProfileURL(editing.id);
    },
    onSuccess: ({ proxyURL }) => {
      setRevealedProxyURL(proxyURL);
      setProxyVisible(true);
      setForm((current) => ({ ...current, proxyURL }));
    },
    onError: (error) => toast.error(error instanceof Error ? error.message : t("settings.egress.operationFailed")),
  });
  const remove = useMutation({
    mutationFn: (id: string) => deleteEgressProxyProfile(id),
    onSuccess: () => {
      if (page > 1 && query.data?.items.length === 1) setPage(page - 1);
      void queryClient.invalidateQueries({ queryKey: ["egress-proxy-profiles"] });
      setDeleting(undefined);
      toast.success(t("egressProxyProfiles.deleted"));
    },
    onError: (error) => toast.error(error instanceof Error ? error.message : t("settings.egress.operationFailed")),
  });

  function openCreate() {
    setForm(emptyForm);
    setProxyVisible(false);
    setRevealedProxyURL("");
    setEditing(null);
  }

  function openEdit(value: EgressProxyProfileDTO) {
    setForm({ name: value.name, proxyURL: "" });
    setProxyVisible(false);
    setRevealedProxyURL("");
    setEditing(value);
  }

  const title = editing === undefined ? t("egressProxyProfiles.libraryTitle") : editing ? t("egressProxyProfiles.editTitle") : t("egressProxyProfiles.addTitle");
  const description = editing ? t("egressProxyProfiles.dialogDescription") : t("egressProxyProfiles.libraryDescription");

  return (
    <>
      <Dialog open={open} onOpenChange={onOpenChange}>
        <DialogContent className={cn(
          "max-h-[calc(100svh-2rem)]",
          editing === undefined
            ? "flex min-h-0 flex-col overflow-hidden sm:max-w-[780px]"
            : "overflow-y-auto sm:max-w-[520px]",
        )}>
          <DialogHeader className="shrink-0 pr-8">
            <DialogTitle>{title}</DialogTitle>
            <DialogDescription>{description}</DialogDescription>
          </DialogHeader>

          {editing === undefined ? (
            <div className="flex min-h-0 flex-col gap-3">
              <div className="flex shrink-0 flex-col gap-2 sm:flex-row sm:items-center">
                <div className="relative min-w-0 flex-1 sm:max-w-72">
                  <Search className="pointer-events-none absolute left-2.5 top-1/2 size-3.5 -translate-y-1/2 text-muted-foreground" />
                  <Input type="search" autoComplete="off" data-1p-ignore data-lpignore="true" data-form-type="other" className="h-8 pl-8 text-xs" value={search} onChange={(event) => { setSearch(event.target.value); setPage(1); }} placeholder={t("egressProxyProfiles.search")} aria-label={t("egressProxyProfiles.search")} />
                </div>
                <Button type="button" size="sm" variant="secondary" className="sm:ml-auto" onClick={openCreate}><Plus />{t("egressProxyProfiles.add")}</Button>
              </div>
              <div className="max-h-[460px] min-h-0 overflow-auto rounded-md border">
                {query.isError ? <ErrorState message={query.error.message} onRetry={() => void query.refetch()} /> : null}
                {!query.isError ? <Table className="table-fixed max-sm:block max-sm:[&_tbody]:block max-sm:[&_thead]:block max-sm:[&_tr]:grid max-sm:[&_tr]:grid-cols-[minmax(0,1fr)_auto] max-sm:[&_[colspan]]:col-span-full">
                  <TableHeader><TableRow className="hover:bg-transparent"><TableHead className="sm:w-[24%] max-sm:flex max-sm:items-center">{t("egressProxyProfiles.name")}</TableHead><TableHead className="hidden sm:table-cell">{t("egressProxyProfiles.endpoint")}</TableHead><TableHead className="hidden w-20 text-center sm:table-cell">{t("egressProxyProfiles.nodes")}</TableHead><TableActionHead className="w-32 sm:w-36" /></TableRow></TableHeader>
                  {query.isPending ? <TableBody><TableLoadingRow colSpan={4} /></TableBody> : null}
                  {!query.isPending && query.data.items.length === 0 ? <TableBody><TableRow><TableCell colSpan={4} className="h-24 text-center text-xs text-muted-foreground">{t(search ? "egressProxyProfiles.noMatches" : "egressProxyProfiles.emptyLibrary")}</TableCell></TableRow></TableBody> : null}
                  {!query.isPending ? <TableBody>{query.data.items.map((profile) => (
                    <ProfileRow key={profile.id + ":" + profile.updatedAt} profile={profile} onEdit={openEdit} onDelete={setDeleting} />
                  ))}</TableBody> : null}
                </Table> : null}
              </div>
              {query.data && query.data.total > 0 ? <div className="shrink-0"><Pagination page={query.data.page} pageSize={query.data.pageSize} total={query.data.total} onPageChange={setPage} onPageSizeChange={(value) => { setPageSize(value); setPage(1); }} /></div> : null}
            </div>
          ) : (
            <div>
              <Button type="button" variant="ghost" size="sm" className="mb-3 -ml-2 text-muted-foreground" onClick={() => setEditing(undefined)}><ArrowLeft />{t("egressProxyProfiles.backToLibrary")}</Button>
              <form className="space-y-3.5" onSubmit={(event) => { event.preventDefault(); event.stopPropagation(); if (canSave && !save.isPending) save.mutate(); }}>
                <div className="space-y-2"><Label htmlFor="proxy-profile-name">{t("egressProxyProfiles.name")}</Label><Input id="proxy-profile-name" autoComplete="off" data-1p-ignore data-lpignore="true" data-form-type="other" value={form.name} onChange={(event) => setForm({ ...form, name: event.target.value })} /></div>
                <div className="space-y-2">
                  <Label htmlFor="proxy-profile-url">{t("settings.egress.proxyURL")}</Label>
                  <div className="flex gap-2">
                    <Input id="proxy-profile-url" type={proxyVisible ? "text" : "password"} autoComplete="new-password" data-1p-ignore data-lpignore="true" data-form-type="other"
                      placeholder={editing ? t("settings.egress.keepConfigured") : "socks5h://user:pass@host:port"}
                      aria-describedby="proxy-profile-template-hint" aria-invalid={!!template.issue}
                      value={form.proxyURL} onChange={(event) => setForm({ ...form, proxyURL: event.target.value })} />
                    <Button type="button" variant="outline" size="icon" className="shrink-0" disabled={reveal.isPending || (!editing && !form.proxyURL)}
                      aria-label={t(proxyVisible ? "egressProxyProfiles.hide" : "egressProxyProfiles.reveal")}
                      onClick={() => { if (form.proxyURL || !editing || proxyVisible) setProxyVisible(!proxyVisible); else reveal.mutate(); }}>
                      {reveal.isPending ? <Spinner /> : proxyVisible ? <EyeOff /> : <Eye />}
                    </Button>
                  </div>
                  <p className="whitespace-pre-line text-xs leading-5 text-muted-foreground">{t("egressProxyProfiles.protocols")}</p>
                </div>
                <ProxyTemplateField id="proxy-profile-template" state={template} onChange={(value) => setForm({ ...form, template: value })} />
                <DialogFooter>
                  <Button type="button" variant="secondary" size="sm" onClick={() => setEditing(undefined)}>{t("common.cancel")}</Button>
                  <Button type="submit" size="sm" disabled={save.isPending || !canSave}>{save.isPending ? <Spinner /> : null}{t("common.save")}</Button>
                </DialogFooter>
              </form>
            </div>
          )}
        </DialogContent>
      </Dialog>

      <AlertDialog open={Boolean(deleting)} onOpenChange={(next) => { if (!next) setDeleting(undefined); }}><AlertDialogContent><AlertDialogHeader><AlertDialogTitle>{t("egressProxyProfiles.deleteTitle")}</AlertDialogTitle><AlertDialogDescription>{t("egressProxyProfiles.deleteDescription", { name: deleting?.name })}</AlertDialogDescription></AlertDialogHeader><AlertDialogFooter><AlertDialogCancel disabled={remove.isPending}>{t("common.cancel")}</AlertDialogCancel><AlertDialogAction className="bg-destructive text-white hover:bg-destructive/90" disabled={remove.isPending} onClick={(event) => { event.preventDefault(); if (deleting) remove.mutate(deleting.id); }}>{remove.isPending ? <Spinner /> : null}{t("common.delete")}</AlertDialogAction></AlertDialogFooter></AlertDialogContent></AlertDialog>
    </>
  );
}

function ProfileRow({ profile, onEdit, onDelete }: {
  profile: EgressProxyProfileDTO;
  onEdit: (profile: EgressProxyProfileDTO) => void;
  onDelete: (profile: EgressProxyProfileDTO) => void;
}) {
  const { t } = useTranslation();
  const probe = useMutation({ mutationFn: testEgressProxyProfile, retry: false, gcTime: 0 });
  const result = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (probe.isSuccess || probe.isError) result.current?.scrollIntoView({ block: "nearest" });
  }, [probe.isSuccess, probe.isError]);
  return (
    <>
      <TableRow>
        <TableCell className="text-xs">
          <span className="flex flex-wrap items-center gap-1.5">
            <span className="truncate font-medium" title={profile.name}>{profile.name}</span>
            <ProxyTypeBadge sticky={profile.sticky} />
          </span>
          <span className="block truncate text-muted-foreground sm:hidden">{t("egressProxyProfiles.nodeCount", { count: profile.boundNodeCount })}</span>
        </TableCell>
        <TableCell className="hidden sm:table-cell">
          <div className="min-w-0" title={`${profile.proxyDisplay || ""} · ${profile.proxyFingerprint || ""}`}>
            <p className="truncate text-xs font-medium">{profile.proxyDisplay}</p>
            {profile.proxyFingerprint && <p className="font-mono text-[10px] text-muted-foreground">#{profile.proxyFingerprint}</p>}
          </div>
        </TableCell>
        <TableCell className="hidden text-center text-xs tabular-nums sm:table-cell">{profile.boundNodeCount}</TableCell>
        <TableActionCell className="w-32 sm:w-36">
          <div className="flex items-center justify-end gap-1">
            <Button type="button" variant="outline" size="sm" disabled={probe.isPending}
              aria-label={t("connectionTrace.testProfile", { name: profile.name })} onClick={() => probe.mutate(profile.id)}>
              {probe.isPending ? <Spinner /> : <Activity />}
              {t(probe.isPending ? "connectionTrace.testing" : "connectionTrace.test")}
            </Button>
            <DropdownMenu>
              <DropdownMenuTrigger asChild><Button type="button" variant="ghost" size="icon" className="size-8" aria-label={t("common.actions")}><MoreHorizontal /></Button></DropdownMenuTrigger>
              <DropdownMenuContent align="end">
                <DropdownMenuItem onClick={() => onEdit(profile)}><Pencil />{t("common.edit")}</DropdownMenuItem>
                <DropdownMenuSeparator />
                <DropdownMenuItem className="text-destructive focus:text-destructive" disabled={profile.boundNodeCount > 0} onClick={() => onDelete(profile)}>
                  <Trash2 />{profile.boundNodeCount > 0 ? t("egressProxyProfiles.deleteBlocked", { count: profile.boundNodeCount }) : t("common.delete")}
                </DropdownMenuItem>
              </DropdownMenuContent>
            </DropdownMenu>
          </div>
        </TableActionCell>
      </TableRow>
      {(probe.data || probe.isError) && <TableRow className="bg-muted/25">
        <TableCell colSpan={4} className="px-3 py-2.5">
          <div ref={result} role="status" className="text-xs">
            {probe.data ? <ProbeResult result={probe.data} /> : <p className="text-destructive">{probe.error?.message || t("settings.egress.operationFailed")}</p>}
          </div>
        </TableCell>
      </TableRow>}
    </>
  );
}

function ProbeResult({ result }: { result: ProfileProbe }) {
  const { t } = useTranslation();
  const { errorCode, httpStatus, exitIp, country, latencyMs, phases } = result;
  const connect = errorCode?.match(/^connect_([1-5][0-9]{2})$/);
  const failure = !errorCode ? "" : connect
    ? t(connect[1] === "407" ? "connectionTrace.error.auth" : "connectionTrace.error.tunnel", { status: connect[1] })
    : t(["connectionTrace.error." + errorCode, "connectionTrace.error.connection"], { status: httpStatus });
  return (
    <>
      <div className="flex flex-wrap items-center gap-x-3 gap-y-1 leading-5">
        {errorCode ? (
          <span className="inline-flex items-center gap-1.5 font-medium text-destructive"><CircleAlert className="size-4 shrink-0" />{failure}</span>
        ) : (
          <>
            <span className="inline-flex items-center gap-1.5 font-medium text-emerald-700 dark:text-emerald-400"><CircleCheck className="size-4" />{t("connectionTrace.online")}</span>
            <span className="break-all font-mono">{exitIp}{country && " · " + country}</span>
          </>
        )}
        <span className="tabular-nums">{latencyMs} ms</span>
        <time className="ml-auto text-muted-foreground tabular-nums" dateTime={result.testedAt}>{new Date(result.testedAt).toLocaleTimeString()}</time>
      </div>
      <ConnectionPhases phases={phases} failed={!!errorCode && errorCode !== "http" && errorCode !== "invalid_response"} />
    </>
  );
}

type ProxyProfilePickerProps = {
  disabledIds?: readonly string[];
  id: string;
  emptyLabel: string;
  usage: "node" | "task";
  value: string;
  onChange: (value: string) => void;
  onCreate: () => void;
};

export function ProxyProfilePicker({ id, emptyLabel, usage, value, onChange, onCreate, disabledIds }: ProxyProfilePickerProps) {
  const { t } = useTranslation();
  const [open, setOpen] = useState(false);
  const [search, setSearch] = useState("");
  const [page, setPage] = useState(1);
  const debouncedSearch = useDebouncedValue(search);
  const pageSize = 20;
  const profiles = useQuery({
    queryKey: ["egress-proxy-profiles", "picker", page, debouncedSearch],
    queryFn: () => listEgressProxyProfiles({ page, pageSize, search: debouncedSearch }),
    enabled: open,
    staleTime: 30_000,
  });
  const selected = useQuery(selectedProxyQuery(value));
  let selectedLabel = emptyLabel;
  if (value) {
    if (selected.isError) selectedLabel = t("egressProxyProfiles.selectionUnavailable", { id: value });
    else if (!selected.data) selectedLabel = t("egressProxyProfiles.loadingSelection");
    else selectedLabel = usage === "task" ? selected.data.name : `${selected.data.name} · ${selected.data.proxyDisplay || "—"}`;
  }
  const pages = Math.max(1, Math.ceil((profiles.data?.total ?? 0) / pageSize));

  function choose(next: string) {
    onChange(next);
    setOpen(false);
  }

  return (
    <Popover open={open} onOpenChange={(next) => { setOpen(next); if (next) setPage(1); }}>
      <PopoverTrigger asChild>
        <Button id={id} type="button" variant="outline" role="combobox" aria-expanded={open} className={cn("w-full min-w-0 justify-between px-3 font-normal", usage === "task" && "rounded-md border-0 bg-secondary/55")}>
          <span className="flex min-w-0 items-center gap-2">
            <span className="truncate text-left">{selectedLabel}</span>
            {value && selected.isSuccess && <ProxyTypeBadge sticky={selected.data.sticky} />}
          </span>
          <ChevronsUpDown className="ml-2 size-4 shrink-0 text-muted-foreground" />
        </Button>
      </PopoverTrigger>
      <PopoverContent align="start" className="max-h-[var(--radix-popover-content-available-height)] w-[var(--radix-popover-trigger-width)] min-w-[min(17rem,90vw)] overflow-y-auto p-2">
        <div className="relative">
          <Search className="pointer-events-none absolute left-2.5 top-1/2 size-3.5 -translate-y-1/2 text-muted-foreground" />
          <Input type="search" autoComplete="off" data-1p-ignore data-lpignore="true" data-form-type="other" className="h-8 pl-8 text-xs" value={search} onChange={(event) => { setSearch(event.target.value); setPage(1); }} placeholder={t("egressProxyProfiles.search")} aria-label={t("egressProxyProfiles.search")} />
        </div>
        <div className="mt-2 max-h-56 space-y-0.5 overflow-y-auto overscroll-contain" role="listbox" aria-label={t("egressProxyProfiles.assignment")}>
          <button type="button" role="option" aria-selected={value === ""} className={cn("flex min-h-9 w-full items-center gap-2 rounded-md px-2 text-left text-xs hover:bg-accent", value === "" && "bg-accent/60")} onClick={() => choose("")}>
            <Check className={cn("size-3.5 shrink-0", value !== "" && "invisible")} />
            <span className="truncate">{emptyLabel}</span>
          </button>
          {profiles.isPending ? <div className="flex min-h-16 items-center justify-center"><Spinner /></div> : null}
          {profiles.isError ? <p className="p-3 text-center text-xs text-destructive">{profiles.error.message}</p> : null}
          {!profiles.isPending && !profiles.isError && profiles.data?.items.length === 0 ? <p className="p-3 text-center text-xs text-muted-foreground">{t("egressProxyProfiles.noMatches")}</p> : null}
          {profiles.data?.items.map((profile) => <button key={profile.id} type="button" role="option" disabled={disabledIds?.includes(profile.id)} aria-selected={value === profile.id} className={cn("flex disabled:opacity-40 disabled:cursor-not-allowed min-h-11 w-full items-center gap-2 rounded-md px-2 text-left hover:bg-accent", value === profile.id && "bg-accent/60")} onClick={() => choose(profile.id)}>
            <Check className={cn("size-3.5 shrink-0", value !== profile.id && "invisible")} />
            <span className="min-w-0 flex-1">
              <span className="flex items-center gap-2 text-xs font-medium">
                <span className="truncate">{profile.name}</span>
                <ProxyTypeBadge sticky={profile.sticky} />
              </span>
              <span className="block truncate text-[11px] text-muted-foreground">
                {profile.proxyDisplay || "—"}{usage === "node" && <> · {t("egressProxyProfiles.nodeCount", { count: profile.boundNodeCount })}</>}
              </span>
            </span>
          </button>)}
        </div>
        {profiles.data && profiles.data.total > pageSize ? <div className="mt-2 flex h-8 items-center justify-between border-t px-1 pt-2"><span className="text-[11px] text-muted-foreground">{t("common.pageOf", { page, pages })}</span><div className="flex gap-0.5"><Button type="button" variant="ghost" size="icon" className="size-7" disabled={page <= 1} onClick={() => setPage(page - 1)} aria-label={t("common.previousPage")}><ChevronLeft /></Button><Button type="button" variant="ghost" size="icon" className="size-7" disabled={page >= pages} onClick={() => setPage(page + 1)} aria-label={t("common.nextPage")}><ChevronRight /></Button></div></div> : null}
        <div className="mt-2 border-t pt-2">
          <Button type="button" variant="ghost" size="sm" className="w-full justify-start text-muted-foreground" onClick={() => { setOpen(false); onCreate(); }}><Plus />{t("egressProxyProfiles.createFromPicker")}</Button>
        </div>
      </PopoverContent>
    </Popover>
  );
}
