import { ChevronRight, Copy, ExternalLink, FileJson2, LockKeyhole } from "lucide-react";
import { useTranslation } from "react-i18next";
import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Dialog, DialogClose, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle, DialogTrigger } from "@/components/ui/dialog";
import type { MuseDiagnostic } from "./muse-register-api";
import { metaCheckpointUrl } from "./web-checkpoint";

const ns = "museRegister.upstream";
const codeStyle = "min-w-0 overflow-auto whitespace-pre-wrap break-words p-3 font-mono text-xs leading-5 [overflow-wrap:anywhere]";

export function UpstreamButton({ diagnostic }: { diagnostic?: MuseDiagnostic }) {
  const { t } = useTranslation();
  const reply = diagnostic?.upstream;
  if (!reply) return null;
  const body = reply.format === "html" ? undefined : reply.body;
  const omitted = ["html", "empty", "large"].includes(reply.format) ? reply.format : "omitted";
  const format = reply.format === "other" && body ? t(ns + ".binary") : t(ns + ".formats." + reply.format);
  const heading = t(ns + (reply.extracted ? ".snapshot" : ".body"));
  async function copyBody() {
    if (!body) return;
    try {
      await navigator.clipboard.writeText(body);
      toast.success(t("common.copied"));
    } catch {
      toast.error(t("common.copyFailed"));
    }
  }

  return (
    <Dialog>
      <DialogTrigger asChild>
        <Button variant="outline" size="sm" type="button" className="h-7 gap-1.5 bg-background px-2 text-xs font-medium text-foreground">
          <FileJson2 className="size-3.5" />{t(ns + ".view")}
        </Button>
      </DialogTrigger>
      <DialogContent className="max-h-[90dvh] grid-cols-[minmax(0,1fr)] overflow-y-auto sm:max-w-2xl">
        <DialogHeader className="pr-6 text-left">
          <DialogTitle className="flex flex-wrap items-center gap-2">
            {t(ns + ".title")}
            <Badge variant={reply.status >= 400 ? "destructive" : "secondary"}>HTTP {reply.status}</Badge>
            <span className="text-xs font-normal text-muted-foreground">{format}</span>
          </DialogTitle>
          <DialogDescription className={reply.source || reply.extracted ? "space-y-1 text-xs leading-5" : "sr-only"} asChild>
            <div>
              {reply.source && <code dir="ltr" className="block break-all text-foreground">{reply.source}</code>}
              {reply.extracted && <p>{t(ns + ".extracted")}</p>}
              {!reply.source && !reply.extracted && heading}
            </div>
          </DialogDescription>
        </DialogHeader>
        {body ? (
          <div className="min-w-0 overflow-hidden rounded-lg border bg-muted/35">
            <div className="flex items-center justify-between gap-2 border-b bg-background px-3 py-1.5">
              <span className="text-sm font-medium">{heading}</span>
              <Button variant="ghost" size="sm" type="button" className="h-7 gap-1.5 px-2 text-xs" onClick={copyBody}>
                <Copy className="size-3.5" />{t(ns + ".copy")}
              </Button>
            </div>
            <pre dir="ltr" tabIndex={0} className={codeStyle + " max-h-[48dvh]"}>{body}</pre>
          </div>
        ) : (
          <p className="rounded-lg border bg-muted/40 p-3 text-sm leading-6 [overflow-wrap:anywhere]">
            {reply.format === "html" ? t(ns + ".html") : reply.message || t(ns + "." + omitted)}
          </p>
        )}
        {(reply.code || diagnostic.errorCode || reply.location) && (
          <dl className="grid min-w-0 grid-cols-[auto_minmax(0,1fr)] gap-x-4 gap-y-2 text-xs leading-5">
            {reply.location && <><dt className="text-muted-foreground">{t(ns + ".location")}</dt><dd className="break-all font-mono">{reply.location}</dd></>}
            {reply.code && <><dt className="text-muted-foreground">{t(ns + ".code")}</dt><dd className="break-all font-mono">{reply.code}</dd></>}
            {diagnostic.errorCode && <><dt className="text-muted-foreground">{t(ns + ".local")}</dt><dd className="break-all font-mono">{diagnostic.errorCode}</dd></>}
          </dl>
        )}
        {reply.headers && (
          <details className="group min-w-0 rounded-lg border">
            <summary className="flex cursor-pointer list-none items-center gap-1.5 px-3 py-2.5 text-xs font-medium">
              <ChevronRight className="size-3.5 group-open:rotate-90" />{t(ns + ".headers")}
            </summary>
            <pre dir="ltr" tabIndex={0} className={codeStyle + " max-h-[24dvh] border-t"}>{reply.headers}</pre>
          </details>
        )}
        <DialogFooter>
          <DialogClose asChild><Button type="button">{t("common.close")}</Button></DialogClose>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

// Verification can be a normal HTTP 200 access decision or a native
// challenge. A historical checkpoint alone is not proof of any subtype.
export function VerificationNotice({ diagnostic, result, note, title }: {
  diagnostic: MuseDiagnostic & { verificationKind?: string };
  result?: string;
  note?: string;
  title?: string;
}) {
  const { t } = useTranslation();
  const reply = diagnostic.upstream;
  const check = reply?.verification;
  const kind = check?.kind || diagnostic.verificationKind || (result === "age" || result === "face" ? result : undefined);
  const label = kind || "missing";
  const web = kind === "web";
  const checkpointUrl = web && reply?.format === "json" ? metaCheckpointUrl(reply.body) : undefined;
  const key = "museRegister.verification.";
  if (!kind && result !== "checkpoint") return (
    <>
      {note && <p role="status" className="rounded-lg border border-amber-500/25 bg-amber-500/5 p-3 text-sm leading-6">{note}</p>}
      <UpstreamButton diagnostic={diagnostic} />
    </>
  );
  return (
    <div role="status" className="min-w-0 space-y-2 rounded-xl border border-amber-500/30 bg-amber-500/5 p-3 text-sm">
      <div className="flex flex-wrap items-center gap-2">
        <LockKeyhole className="size-4 shrink-0 text-amber-600 dark:text-amber-400" />
        <span className="font-medium">{title || t(key + label, { defaultValue: t(key + "other") })}</span>
        {reply?.source && <code dir="ltr" className="min-w-0 break-all text-xs text-muted-foreground">{reply.source}</code>}
      </div>
      {web && (
        <p className="text-pretty text-sm leading-6 text-foreground">
          {reply?.source === "POST /api/hatch/accept-tos" && t(key + "termsPending")}
          {t(key + (checkpointUrl ? "webHelp" : "webNoLink"))}
        </p>
      )}
      {check?.field && check.value && (
        <code dir="ltr" className="block whitespace-pre-wrap break-all font-mono text-xs leading-5" aria-label={t(key + "signal")}>{check.field} = {check.value}</code>
      )}
      {!reply && <p className="text-xs leading-5 text-muted-foreground">{t(key + (kind ? "noReceipt" : "legacy"))}</p>}
      {note && <p className="text-xs leading-5 text-muted-foreground">{note}</p>}
      <div className="flex flex-wrap items-center gap-2">
        {checkpointUrl && (
          <Button asChild size="sm" className="h-7 px-2.5 text-xs">
            <a href={checkpointUrl} target="_blank" rel="noopener noreferrer"><ExternalLink />{t(key + "openWeb")}</a>
          </Button>
        )}
        <UpstreamButton diagnostic={diagnostic} />
      </div>
    </div>
  );
}
