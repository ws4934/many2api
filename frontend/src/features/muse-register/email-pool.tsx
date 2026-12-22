import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { CheckCircle2, ExternalLink, Mail, RefreshCw, Send, UserPlus } from "lucide-react";
import { type ReactNode, useState } from "react";
import { useTranslation } from "react-i18next";
import { toast } from "sonner";
import { AlertDialog, AlertDialogCancel, AlertDialogContent, AlertDialogDescription, AlertDialogFooter, AlertDialogHeader, AlertDialogTitle } from "@/components/ui/alert-dialog";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Spinner } from "@/components/ui/spinner";
import { Textarea } from "@/components/ui/textarea";
import { Tabs, TabsContent, TabsList, TabsTrigger } from "@/components/ui/tabs";
import { Pagination } from "@/shared/components/pagination";
import { useDebouncedValue } from "@/shared/hooks/use-debounced-value";
import { clampPage } from "@/shared/lib/pagination";
import { MailboxStatus } from "./mailbox-status";
import { gmailPoolQuery, privateMutation } from "./queries";
import { toggleMailbox, importMuseEmailPool, releaseMuseEmailPoolEntry, deleteMuseEmailPoolEntry, startGmailOAuth, completeGmailOAuth, type MuseEmailPoolEntryDTO } from "@/features/muse-register/muse-register-api";

function GmailOAuthForm({ onSaved }: { onSaved: () => void }) {
  const { t } = useTranslation();
  const [callbackUrl, setCallbackUrl] = useState("");
  const [fallbackUrl, setFallbackUrl] = useState("");
  const start = useMutation({ ...privateMutation, mutationFn: startGmailOAuth });
  const complete = useMutation({
    ...privateMutation,
    mutationFn: () => completeGmailOAuth(callbackUrl.trim()),
    onSuccess: (entry) => {
      setFallbackUrl("");
      toast.success(t("museRegister.gmailSaved", { email: entry.email }));
      onSaved();
    },
    onSettled: () => setCallbackUrl(""),
  });
  const busy = start.isPending || complete.isPending;

  function authorize() {
    setCallbackUrl("");
    setFallbackUrl("");
    complete.reset();
    // Keep this form open even if the browser blocks the new tab.
    const popup = window.open("", "_blank");
    if (popup) popup.opener = null;
    start.mutate(undefined, {
      onSuccess: ({ authorizeUrl }) => {
        if (popup && !popup.closed) popup.location.replace(authorizeUrl);
        else setFallbackUrl(authorizeUrl);
        start.reset();
      },
      onError: () => popup?.close(),
    });
  }

  return (
    <form className="space-y-4" onSubmit={(event) => {
      event.preventDefault();
      if (callbackUrl.trim() && !busy) complete.mutate();
    }}>
      <div className="space-y-2">
        <Button type="button" variant="outline" disabled={busy} onClick={authorize}>
          {start.isPending ? <Spinner /> : <ExternalLink />}{t("museRegister.openGoogle")}
        </Button>
        {fallbackUrl && (
          <p className="text-xs" role="status">
            <a href={fallbackUrl} target="_blank" rel="noreferrer" className="underline underline-offset-4">{t("museRegister.openBlocked")}</a>
          </p>
        )}
        {start.isError && <p role="alert" className="text-xs text-destructive">{start.error.message}</p>}
      </div>
      <div className="space-y-2">
        <Label htmlFor="gmail-callback-url">{t("museRegister.gmailCallback")}</Label>
        <Input id="gmail-callback-url" type="password" autoComplete="off" data-1p-ignore data-lpignore="true" spellCheck={false}
          maxLength={16384} required disabled={busy} placeholder="http://127.0.0.1/?state=…&code=…" value={callbackUrl}
          aria-describedby="gmail-callback-help" onChange={(event) => {
            if (complete.isError) complete.reset();
            setCallbackUrl(event.target.value);
          }} />
        <p id="gmail-callback-help" className="text-xs leading-5 text-muted-foreground">{t("museRegister.gmailCallbackHelp")}</p>
        {complete.isError && <p role="alert" className="text-xs leading-5 text-destructive">{complete.error.message}</p>}
      </div>
      <Button type="submit" disabled={!callbackUrl.trim() || busy}>
        {complete.isPending ? <Spinner /> : <CheckCircle2 />}{t("museRegister.finishGmail")}
      </Button>
    </form>
  );
}

export function MuseEmailPoolPanel({ onLogin, loginRoute, loginDisabled, loginProbeOption }: {
  loginProbeOption?: ReactNode;
  onLogin: (id: number, accountId?: number) => void; loginRoute?: string; loginDisabled: boolean;
}) {
  const { t } = useTranslation();
  const queryClient = useQueryClient();
  const [lines, setLines] = useState("");
  const [login, setLogin] = useState<MuseEmailPoolEntryDTO | null>(null);
  const [confirmation, setConfirmation] = useState<{ entry: MuseEmailPoolEntryDTO; remove: boolean } | null>(null);
  const [search, setSearch] = useState("");
  const [filter, setFilter] = useState("");
  const [page, setPage] = useState(1);
  const [pageSize, setPageSize] = useState(20);
  const query = useDebouncedValue(search.trim());
  const searching = query !== search.trim();
  const poolQuery = useQuery({
    ...gmailPoolQuery(page, pageSize, query, filter),
    enabled: !searching,
    refetchInterval: ({ state }) => state.data?.items.some((item) =>
      item.state === "reserved" || item.state === "cooldown") ? 15_000 : false,
  });
  if (poolQuery.data && !searching) {
    const valid = clampPage(page, poolQuery.data.total, pageSize);
    if (valid !== page) setPage(valid);
  }
  const refresh = () => { void queryClient.invalidateQueries({ queryKey: ["muse-email-pool"] }); };
  const importMutation = useMutation({
    ...privateMutation,
    mutationFn: (list: string[]) => importMuseEmailPool(list),
    onSuccess: (data) => {
      toast.success(t("museRegister.poolImported", { imported: data.imported, skipped: data.skipped }));
      setLines("");
      refresh();
    },
    onError: (error: Error) => toast.error(error.message),
  });
  const releaseMutation = useMutation({
    ...privateMutation,
    mutationFn: (id: number) => releaseMuseEmailPoolEntry(id),
    onSuccess: () => { toast.success(t("museRegister.poolReleased")); refresh(); },
    onError: (error: Error) => toast.error(error.message),
  });
  const deleteMutation = useMutation({
    ...privateMutation,
    mutationFn: (id: number) => deleteMuseEmailPoolEntry(id),
    onSuccess: () => { toast.success(t("museRegister.poolDeleted")); refresh(); },
    onError: (error: Error) => toast.error(error.message),
  });
  const handleImport = () => {
    const list = lines.split(/\r?\n/).map((item) => item.trim()).filter(Boolean);
    if (!list.length) { toast.error(t("museRegister.poolEmpty")); return; }
    importMutation.mutate(list, { onSettled: importMutation.reset });
  };
  const items = searching ? [] : poolQuery.data?.items ?? [];
  const toggle = useMutation({
    ...privateMutation, mutationFn: toggleMailbox, onSuccess: refresh,
    onError: (error: Error) => toast.error(error.message),
  });
  const changing = releaseMutation.isPending || deleteMutation.isPending || toggle.isPending;
  return (
    <div className="grid gap-4 xl:grid-cols-[minmax(0,0.9fr)_minmax(0,1.3fr)]">
      <section className="min-w-0 rounded-xl border border-border/70 bg-card p-4">
        <div className="mb-3 flex items-center gap-2">
          <UserPlus className="h-4 w-4 text-primary" />
          <h2 className="text-sm font-medium">{t("museRegister.poolAddTitle")}</h2>
        </div>
        <Tabs defaultValue="oauth" className="gap-4">
          <TabsList>
            <TabsTrigger value="oauth">{t("museRegister.googleAuth")}</TabsTrigger>
            <TabsTrigger value="import">{t("museRegister.credentialImport")}</TabsTrigger>
          </TabsList>
          <TabsContent value="oauth"><GmailOAuthForm onSaved={refresh} /></TabsContent>
          <TabsContent value="import" className="space-y-2">
            <Label htmlFor="muse-pool-lines">{t("museRegister.poolAddLines")}</Label>
            <Textarea id="muse-pool-lines" rows={8} value={lines} onChange={(event) => setLines(event.target.value)} className="font-mono text-xs" placeholder={"user1@gmail.com----client_id----client_secret----refresh_token\nuser2@gmail.com----ya29.access_token"} />
            <p className="text-xs text-muted-foreground">{t("museRegister.poolAddHelp")}</p>
            <Button onClick={handleImport} disabled={importMutation.isPending}>{importMutation.isPending ? <Spinner /> : <Send />}{t("museRegister.poolImport")}</Button>
          </TabsContent>
        </Tabs>
      </section>
      <section className="min-w-0 rounded-xl border border-border/70 bg-card p-4">
        <div className="mb-3 flex flex-wrap items-center gap-2">
          <Mail className="h-4 w-4 text-primary" />
          <h2 className="text-sm font-medium">{t("museRegister.poolTitle")}</h2>
          {poolQuery.data && !searching && <Badge variant="secondary">{poolQuery.data.total}</Badge>}
          <Button className="ml-auto" variant="ghost" size="sm" onClick={refresh} disabled={poolQuery.isFetching || searching}><RefreshCw />{t("common.refresh")}</Button>
        </div>
        <div role="group" aria-label={t("museRegister.filterStatus")} className="mb-3 flex flex-wrap gap-1">
          {["", "available", "login", "waitlist", "verification", "review", "reserved", "bound", "unavailable"].map((key) => (
            <button type="button" key={key} aria-pressed={filter === key}
              className="rounded-md px-2.5 py-1.5 text-xs font-medium text-muted-foreground hover:bg-muted aria-pressed:bg-primary aria-pressed:text-primary-foreground"
              onClick={() => { setFilter(key); setPage(1); }}>
              {t(`museRegister.poolFilters.${key || "all"}`)}
            </button>
          ))}
        </div>
        <Input type="search" className="mb-3" maxLength={320} autoComplete="off" placeholder={t("museRegister.searchEmail")}
          aria-label={t("museRegister.searchEmail")} value={search} onChange={(event) => { setSearch(event.target.value); setPage(1); }} />
        {searching || poolQuery.isPending ? <div className="flex items-center gap-2 text-xs text-muted-foreground"><Spinner />{t("common.loading")}</div> : null}
        {poolQuery.isError ? <p className="text-xs text-destructive">{poolQuery.error.message}</p> : null}
        {!searching && poolQuery.isSuccess && !items.length ? <p className="py-8 text-center text-xs text-muted-foreground">{t(query || filter ? "common.noData" : "museRegister.poolEmptyList")}</p> : null}
        <div key={`${query}:${page}:${pageSize}`} className="max-h-[460px] space-y-2 overflow-auto pr-1">
          {items.map((entry) => (
            <PoolRow key={entry.id} entry={entry} busy={changing} onToggle={() => toggle.mutate({ id: entry.id, disabled: entry.state !== "disabled" })}
              onLogin={entry.canLogin ? () => setLogin(entry) : undefined} loginDisabled={loginDisabled}
              onRelease={() => setConfirmation({ entry, remove: false })} onDelete={() => setConfirmation({ entry, remove: true })} />
          ))}
        </div>
        {poolQuery.data && !searching && poolQuery.data.total > 20 && (
          <Pagination className="mt-3" page={page} pageSize={pageSize} total={poolQuery.data.total} pageSizeOptions={[20, 50, 100]}
            onPageChange={setPage} onPageSizeChange={(size) => { setPageSize(size); setPage(1); }} />
        )}
      </section>
      <AlertDialog open={!!login} onOpenChange={(open) => { if (!open) setLogin(null); }}>
        {login && (
          <AlertDialogContent>
            <AlertDialogHeader>
              <AlertDialogTitle>{t("museRegister.reviewLogin")}</AlertDialogTitle>
              <AlertDialogDescription className="break-all">{login.email}</AlertDialogDescription>
              <p className="text-sm">{login.accountId ? t("museRegister.reviewBound", { id: login.accountId }) : t("museRegister.reviewLoginHelp")}</p>
              <p className="text-sm text-muted-foreground">{t("museRegister.loginProxy")} · {loginRoute || t("museRegister.readFailed")}</p>
            </AlertDialogHeader>
            {loginProbeOption}
            <AlertDialogFooter>
              <AlertDialogCancel>{t("common.cancel")}</AlertDialogCancel>
              <Button disabled={loginDisabled || !loginRoute} onClick={() => onLogin(login.id, login.accountId)}>{t("museRegister.continueLogin")}</Button>
            </AlertDialogFooter>
          </AlertDialogContent>
        )}
      </AlertDialog>
      <AlertDialog open={!!confirmation} onOpenChange={(open) => { if (!open && !changing) setConfirmation(null); }}>
        {confirmation && (
          <AlertDialogContent>
            <AlertDialogHeader>
              <AlertDialogTitle>{t(confirmation.remove ? "museAccess.removeTitle" : "museAccess.releaseTitle")}</AlertDialogTitle>
              <AlertDialogDescription className="break-all">{confirmation.entry.email}</AlertDialogDescription>
              <p className="text-sm">{t(confirmation.remove ? "museAccess.removeHelp" : "museAccess.releaseHelp")}</p>
            </AlertDialogHeader>
            <AlertDialogFooter>
              <AlertDialogCancel disabled={changing}>{t("common.cancel")}</AlertDialogCancel>
              <Button type="button" disabled={changing} variant={confirmation.remove ? "destructive" : "default"} onClick={() => {
                const mutation = confirmation.remove ? deleteMutation : releaseMutation;
                mutation.mutate(confirmation.entry.id, { onSettled: () => setConfirmation(null) });
              }}>{t(confirmation.remove ? "museAccess.remove" : "museAccess.release")}</Button>
            </AlertDialogFooter>
          </AlertDialogContent>
        )}
      </AlertDialog>
    </div>
  );
}

function PoolRow({ entry, busy, onLogin, loginDisabled, onRelease, onDelete, onToggle }: {
  onLogin?: () => void; loginDisabled: boolean;
  entry: MuseEmailPoolEntryDTO; onToggle: () => void; busy: boolean; onRelease: () => void; onDelete: () => void;
}) {
  const { t } = useTranslation();
  const state = entry.state ?? (entry.status === "unused" ? "available" : "review");
  const issue = state === "invalid" || state === "cooldown" ? entry.lastError : undefined;
  const locked = state === "reserved" || state === "bound";
  return (
    <div className="flex min-w-0 flex-wrap items-center gap-2 rounded-lg border border-border/60 bg-secondary/15 px-3 py-2 text-xs">
      <div className="min-w-36 flex-1">
        <p className="break-all text-sm">{entry.email}</p>
        {entry.accountId && <span className="text-muted-foreground">{t("museRegister.savedAccountId")} · {entry.accountId}
          {entry.canReview && ` · ${t("museRegister.poolState.bound")}`}</span>}
        {issue && <p className="mt-1 text-muted-foreground">{t(`museRegister.poolIssue.${issue}`, { defaultValue: "" })}</p>}
        {state === "cooldown" && entry.retryAt && <p className="text-muted-foreground">{new Date(entry.retryAt).toLocaleTimeString()}</p>}
      </div>
      <MailboxStatus entry={entry} />
      {(!locked || onLogin) && <div className="ml-auto flex items-center gap-1 max-sm:w-full max-sm:justify-end">
        {onLogin && <Button size="sm" onClick={onLogin} disabled={busy || loginDisabled}>{t("museRegister.reviewLogin")}</Button>}
        {state === "review" && <Button variant="outline" size="sm" onClick={onRelease} disabled={busy}>{t("museAccess.release")}</Button>}
        {!locked && state !== "review" && <Button variant="outline" size="sm" onClick={onToggle} disabled={busy}>
          {t(state === "disabled" ? "common.enable" : "common.disable")}
        </Button>}
        {!locked && state !== "review" && <Button variant="ghost" size="sm" className="text-destructive" onClick={onDelete} disabled={busy}>{t("museAccess.remove")}</Button>}
      </div>}
    </div>
  );
}
