import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { ArrowRight, Check, ChevronRight, CircleAlert, Clock3, Download, LockKeyhole, RefreshCw, Trash2, X } from "lucide-react";
import { useState } from "react";
import type { TFunction } from "i18next";
import { useTranslation } from "react-i18next";
import { toast } from "sonner";

import { AlertDialog, AlertDialogCancel, AlertDialogContent, AlertDialogDescription, AlertDialogFooter, AlertDialogHeader, AlertDialogTitle } from "@/components/ui/alert-dialog";
import { Button } from "@/components/ui/button";
import { Checkbox } from "@/components/ui/checkbox";
import { Sheet, SheetContent, SheetDescription, SheetHeader, SheetTitle } from "@/components/ui/sheet";
import { Spinner } from "@/components/ui/spinner";
import { ConnectionPhases } from "@/shared/components/connection-phases";
import { ApiError } from "@/shared/api/client";
import { Pagination } from "@/shared/components/pagination";
import { clampPage } from "@/shared/lib/pagination";
import { cn } from "@/shared/lib/cn";
import { clearRegistrationRecords, getRegistrationRecord, listRegistrationRecords, recordStates, type RegistrationRecord, type RecordStatus } from "./muse-register-api";
import { UpstreamButton, VerificationNotice } from "./upstream-response";
import { ProxyExit } from "./proxy-exit";
import { CheckBindingButton } from "./binding-dialog";
import { privateMutation, resultLabelKey } from "./queries";

const ns = "museRegister.records";
const pageSizes = [10, 20, 50, 100];
const historyKey = ["muse-registration-records"];

function duration(start: string, end?: string) {
  const seconds = Math.max(0, Math.floor(((end ? Date.parse(end) : Date.now()) - Date.parse(start)) / 1000));
  return seconds < 60 ? `${seconds}s` : `${Math.floor(seconds / 60)}m ${seconds % 60}s`;
}

function downloadRecords(rows: RegistrationRecord[]) {
  const csv = [
    ["email", "status", "registration_result", "proxy", "target", "mode", "account_id", "started_at", "finished_at", "last_step", "error"],
    ...rows.map((r) => [r.email, r.status, r.result, r.proxy || "direct", r.target, r.loginOnly ? "login" : r.batch ? "batch" : "single", r.accountId, r.createdAt, r.finishedAt, r.lastStep, r.errorMessage]),
  ].map((row) => row.map((raw) => {
    const text = raw ?? "";
    const safe = /^\s*[=+@-]/.test(text) ? "'" + text : text;
    return '"' + safe.replaceAll('"', '""') + '"';
  }).join(",")).join("\r\n");
  const link = document.createElement("a");
  link.href = URL.createObjectURL(new Blob(["\uFEFF", csv], { type: "text/csv;charset=utf-8" }));
  link.download = `muse-registrations-${new Date().toISOString().slice(0, 10)}.csv`;
  link.click();
  setTimeout(() => URL.revokeObjectURL(link.href), 1000);
}

function stepText(t: TFunction, step: string, kind?: string) {
  if (step !== "checkpoint") return t(`${ns}.step.${step}`);
  if (kind === "unknown") return t("museRegister.verification.unknown");
  if (!kind) return t("museRegister.verification.missing");
  if (kind === "other") return t("museRegister.verification.other");
  return t("museRegister.verification.required", { type: t("museRegister.verification." + kind) });
}

function recordSummary(t: TFunction, row: RegistrationRecord) {
  if (row.status === "waitlist" && row.verificationKind) return stepText(t, "checkpoint", row.verificationKind);
  if (row.status === "checkpoint") {
    if (row.verificationKind === "other") return t("museRegister.verification.seeField");
    if (row.verificationKind === "unknown") return t("museRegister.verification.unknown");
    if (row.verificationKind) return t("museRegister.verification.incomplete");
  }
  return row.errorMessage || stepText(t, row.lastStep, row.verificationKind);
}

function StateBadge({ state, loginOnly = false, kind }: { state: RecordStatus; loginOnly?: boolean; kind?: string }) {
  const { t } = useTranslation();
  const Icon = state === "success" ? Check : state === "failed" || state === "blocked" ? X : state === "age" || state === "face" || state === "checkpoint" ? LockKeyhole : Clock3;
  return (
    <span className="inline-flex items-center gap-1 whitespace-nowrap rounded-md border bg-background px-1.5 py-0.5 text-xs font-medium">
      {state !== "cancelled" && <Icon className={cn("size-3.5", state === "success" ? "text-green-600" : state === "failed" ? "text-red-500" :
        state === "running" || state === "queued" ? "text-muted-foreground" : "text-amber-500")} strokeWidth={2.5} />}
      {t(resultLabelKey(state, loginOnly, kind))}
    </span>
  );
}

function RecordDetails({ id }: { id: string }) {
  const { t, i18n } = useTranslation();
  const detail = useQuery({
    queryKey: [...historyKey, id], queryFn: ({ signal }) => getRegistrationRecord(id, signal),
    gcTime: 0, staleTime: 0, retry: false, refetchInterval: ({ state }) => state.data?.finishedAt || state.error ? false : 3000,
  });
  const record = detail.data;
  const verification = record && (record.verificationKind || ["age", "face", "checkpoint"].includes(record.status));
  const date = (value: string) => new Date(value).toLocaleString(i18n.language, { hour12: false });
  return (
    <SheetContent className="w-full overflow-y-auto sm:max-w-lg">
      <SheetHeader className="pr-5 text-left">
        <SheetTitle>{t(ns + (record?.loginOnly ? ".loginDetailTitle" : ".detailTitle"))}</SheetTitle>
        <SheetDescription className="break-all">{record?.email || t(ns + ".timeline")}</SheetDescription>
      </SheetHeader>
      {detail.isPending && <Spinner className="mx-auto mt-10" />}
      {detail.isError && <div role="alert" className="mt-5 flex items-center gap-2 text-sm text-destructive">
        {t(ns + (detail.error instanceof ApiError && detail.error.status === 404 ? ".missing" : ".error"))}
        <Button size="sm" variant="outline" onClick={() => void detail.refetch()}>{t("common.retry")}</Button>
      </div>}
      {record && (
        <>
          <div className="mt-4 flex flex-wrap items-center gap-2 text-xs">
            <StateBadge state={record.status} loginOnly={record.loginOnly} kind={record.verificationKind} />
            <span>{t(ns + (record.loginOnly ? ".login" : record.batch ? ".batch" : ".single"))}</span>
            <span className="ml-auto tabular-nums">{t(ns + ".duration")} {duration(record.createdAt, record.finishedAt)}</span>
          </div>
          {verification && (
            <div className="mt-3"><VerificationNotice diagnostic={record} result={record.status} /></div>
          )}
          <dl className="mt-4 grid grid-cols-[auto_minmax(0,1fr)] gap-x-4 gap-y-2 rounded-xl border bg-muted/30 p-3 text-xs leading-5 [&_dd]:break-all [&_dt]:text-muted-foreground">
            <dt>{t("museRegister.proxy")}</dt><dd>{record.proxy || t("museRegister.stats.direct")}</dd>
            {record.target && <><dt>{t(ns + ".target")}</dt><dd>{record.target}</dd></>}
            {record.accountId && <><dt>{t("museRegister.savedAccountId")}</dt><dd>{record.accountId}</dd></>}
            <dt>{t(ns + ".task")}</dt><dd className="font-mono">{record.id}</dd>
            <dt>{t(ns + ".start")}</dt><dd>{date(record.createdAt)}</dd>
            {record.finishedAt && <><dt>{t(ns + ".end")}</dt><dd>{date(record.finishedAt)}</dd></>}
          </dl>
          {record.errorMessage && !(verification && record.errorCode === "muse_confirm_challenge") && (
            <div role="alert" className="mt-3 flex items-start gap-2 rounded-lg border border-destructive/25 bg-destructive/5 p-3 text-sm text-destructive">
              <CircleAlert className="mt-0.5 size-4 shrink-0" />
              <div className="min-w-0">
                <p className="font-medium">{t(ns + ".failureReason")}</p>
                <p className="mt-1 break-words leading-5">{record.errorMessage}</p>
                <ConnectionPhases phases={record.timeline?.at(-1)?.phases} failed />
              </div>
            </div>
          )}
          {((!verification && record.upstream) || (record.accountId && record.finishedAt)) && (
            <div className="mt-3 flex flex-wrap items-center gap-2">
              {!verification && <UpstreamButton diagnostic={record} />}
              {record.accountId && record.finishedAt && <CheckBindingButton accountId={record.accountId} />}
            </div>
          )}
          <h3 className="mt-6 mb-4 text-sm font-semibold">{t(ns + ".timeline")}</h3>
          <ol className="space-y-0">
            {record.timeline?.map((event, index, timeline) => (
              <li key={index} className="group relative flex gap-3 pb-4 last:pb-0">
                <span aria-hidden className="absolute top-3 bottom-0 left-1.5 w-px bg-border group-last:hidden" />
                <span aria-hidden className={cn("relative mt-1 size-3 shrink-0 rounded-full border-2 border-background bg-muted-foreground/50 ring-1 ring-border",
                  event.step === "released" || event.step === "saved" || (event.step === "finished" && record.status === "success") ? "bg-green-600" :
                  event.step === "blocked" || event.step === "proxy_unavailable" ? "bg-orange-500" : event.step.includes("failed") ? "bg-red-500" : !record.finishedAt && "group-last:bg-primary")} />
                <div className="min-w-0 flex-1">
                  <p className="text-sm leading-5">{stepText(t, event.step === "proxy_check" && !event.toProxy ? "legacy_proxy_check" : event.step, record.verificationKind)}</p>
                  {event.exitIp && <ProxyExit exitIp={event.exitIp} country={event.country} />}
                  {event.toProxy && (event.fromProxy || event.step === "proxy_check" || event.step === "proxy_sid_retry") && (
                    <p className="break-words text-xs leading-5">{event.fromProxy && event.fromProxy + " → "}{event.toProxy}</p>
                  )}
                  {event.step === "proxy_rotated" && timeline[index - 1]?.step === "proxy_unavailable" ? null : <>
                    {(event.step === "proxy_rotated" || event.step === "proxy_unavailable") && <ConnectionPhases phases={event.phases} failed />}
                    {event.reason && <p className="text-xs leading-5 text-muted-foreground">
                      {event.step === "proxy_sid_rotated" ? t(`${ns}.sidReason.${event.reason}`) : event.reason}
                    </p>}
                  </>}
                  {record.errorCode && record.errorCode !== "muse_confirm_challenge" && record.finishedAt && index === (record.timeline?.length ?? 0) - 1 && (
                    <code className="block break-all text-xs text-destructive">{record.errorCode}</code>
                  )}
                  <time dateTime={event.at} className="text-xs tabular-nums text-muted-foreground">{date(event.at)}</time>
                </div>
                <span className="text-xs leading-5 tabular-nums text-muted-foreground">+{duration(record.createdAt, event.at)}</span>
              </li>
            ))}
          </ol>
        </>
      )}
    </SheetContent>
  );
}

export function RegistrationRecords() {
  const { t } = useTranslation();
  const [status, setStatus] = useState("");
  const [page, setPage] = useState(1);
  const [pageSize, setPageSize] = useState(20);
  const [selected, setSelected] = useState<string[]>([]);
  const [opened, setOpened] = useState("");
  const [confirm, setConfirm] = useState(false);
  const client = useQueryClient();
  const query = useQuery({
    queryKey: [...historyKey, status, page, pageSize],
    queryFn: ({ signal }) => listRegistrationRecords(status, page, pageSize, signal),
    gcTime: 0, staleTime: 0, refetchInterval: selected.length ? false : 5000,
  });
  const rows = query.data?.items ?? [];
  const chosen = rows.filter((row) => selected.includes(row.id));
  const all = rows.length > 0 && chosen.length === rows.length;
  function changePage(next: number) {
    setSelected([]);
    setPage(next);
  }
  const clear = useMutation({
    ...privateMutation, mutationFn: clearRegistrationRecords,
    onSuccess: ({ deleted }) => {
      setConfirm(false);
      changePage(1);
      void client.invalidateQueries({ queryKey: historyKey });
      toast.success(t(ns + ".cleared", { count: deleted }));
    },
    onError: (err: Error) => toast.error(err.message),
  });

  // Polling can remove the final row on a filtered page. Reset selection
  // before rendering or exporting anything from the replacement page.
  if (query.data) {
    const validPage = clampPage(page, query.data.total, pageSize);
    if (page !== validPage) changePage(validPage);
  }

  return (
    <section className="min-w-0 space-y-4" aria-labelledby="record-heading">
      <div className="flex items-center justify-between gap-3">
        <div>
          <h2 id="record-heading" className="text-base font-semibold">{t(ns + ".title")}</h2>
          <p className="mt-1 text-xs text-muted-foreground">{t(ns + ".hint")}</p>
        </div>
        <Button variant="ghost" size="sm" disabled={query.isFetching} onClick={() => { setSelected([]); void query.refetch(); }}>
          {query.isFetching ? <Spinner /> : <RefreshCw />}{t("common.refresh")}
        </Button>
      </div>
      <div role="group" aria-label={t(ns + ".result")} className="flex w-fit max-w-full flex-wrap gap-0.5 rounded-lg border bg-muted/60 p-1">
        {["", ...recordStates].map((value) => (
          <button type="button" key={value} aria-pressed={status === value} onClick={() => { setStatus(value); changePage(1); }}
            className="rounded-md px-3 py-1.5 text-xs font-medium text-muted-foreground transition-colors hover:text-foreground aria-pressed:bg-background aria-pressed:text-foreground aria-pressed:shadow-sm">
            {t(value ? `${ns}.status.${value}` : ns + ".all")}
          </button>
        ))}
      </div>
      <div className="flex flex-wrap items-center gap-2">
        <Button size="sm" variant="outline" disabled={!rows.length} onClick={() => setSelected(all ? [] : rows.map((row) => row.id))}>
          {t(ns + (all ? ".deselect" : ".selectPage"))}
        </Button>
        <Button size="sm" variant="outline" disabled={!rows.length} onClick={() => downloadRecords(chosen.length ? chosen : rows)}>
          <Download />{chosen.length ? t(ns + ".exportSelected", { count: chosen.length }) : t(ns + ".export")}
        </Button>
        <Button variant="ghost" size="sm" className="text-muted-foreground hover:text-destructive" onClick={() => setConfirm(true)}>
          <Trash2 />{t(ns + ".clear")}
        </Button>
      </div>
      {query.isError && <p role="alert" className="text-sm text-destructive">{t(ns + ".error")}</p>}
      <div className="divide-y rounded-xl border bg-card">
        {query.isPending && <div className="flex justify-center py-12"><Spinner /></div>}
        {query.isSuccess && !rows.length && <p className="py-12 text-center text-sm text-muted-foreground">{t(ns + ".empty")}</p>}
        {rows.map((row) => (
          <div key={row.id} className="flex min-w-0 items-center gap-3 px-3 py-4 sm:px-4">
            <Checkbox aria-label={row.email} checked={selected.includes(row.id)}
              onCheckedChange={(checked) => setSelected((ids) => checked ? [...ids, row.id] : ids.filter((id) => id !== row.id))} />
            <span className="relative hidden size-9 shrink-0 items-center justify-center rounded-lg border bg-muted text-sm font-medium uppercase text-muted-foreground sm:flex">
              {row.email[0]}
              {(row.status === "success" || row.status === "running") && <span className={cn("absolute -right-1 -bottom-1 size-3 rounded-full border-2 border-card", row.status === "success" ? "bg-green-600" : "bg-amber-500")} />}
            </span>
            <div className="min-w-0 flex-1">
              <div className="flex flex-wrap items-center gap-2">
                <span className="break-all font-mono text-sm">{row.email}</span>
                <StateBadge state={row.status} loginOnly={row.loginOnly} kind={row.verificationKind} />
                {row.loginOnly && row.status !== "success" && <span className="text-xs text-muted-foreground">{t(ns + ".login")}</span>}
              </div>
              <div className="mt-1.5 flex flex-wrap items-center gap-x-2 gap-y-1 text-xs text-muted-foreground">
                <span className="break-all rounded bg-muted px-1.5 py-0.5">{row.proxy || t("museRegister.stats.direct")}</span>
                {row.target && <><ArrowRight className="size-3" /><span className="break-all font-mono text-foreground">{row.target}</span></>}
                <span>{recordSummary(t, row)}</span>
              </div>
            </div>
            <div className="flex shrink-0 flex-col items-end gap-1 sm:flex-row sm:items-center sm:gap-3">
              <span className="whitespace-nowrap text-xs tabular-nums text-muted-foreground">{duration(row.createdAt, row.finishedAt)}</span>
              <Button variant="ghost" size="sm" className="px-1" onClick={() => setOpened(row.id)}>{t(ns + ".detail")}<ChevronRight /></Button>
            </div>
          </div>
        ))}
      </div>
      {query.data && <div className="flex flex-wrap items-center justify-between gap-2">
        <span className="text-xs text-muted-foreground">{t(ns + ".total", { count: query.data.total })}</span>
        <Pagination className="w-auto" page={page} pageSize={pageSize} total={query.data.total} pageSizeOptions={pageSizes}
          onPageChange={changePage} onPageSizeChange={(size) => { setPageSize(size); changePage(1); }} />
      </div>}
      <Sheet open={!!opened} onOpenChange={(open) => { if (!open) setOpened(""); }}>
        {opened && <RecordDetails id={opened} />}
      </Sheet>
      <AlertDialog open={confirm} onOpenChange={(open) => { if (!clear.isPending) setConfirm(open); }}>
        <AlertDialogContent>
          <AlertDialogHeader><AlertDialogTitle>{t(ns + ".clearTitle")}</AlertDialogTitle>
            <AlertDialogDescription>{t(ns + ".clearHelp")}</AlertDialogDescription></AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel disabled={clear.isPending}>{t("common.cancel")}</AlertDialogCancel>
            <Button variant="destructive" disabled={clear.isPending} onClick={() => clear.mutate()}>{t("common.clear")}</Button>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </section>
  );
}
