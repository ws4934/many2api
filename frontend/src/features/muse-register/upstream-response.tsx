import { ChevronRight, Copy, FileJson2 } from "lucide-react";
import { useTranslation } from "react-i18next";
import { toast } from "sonner";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Dialog, DialogClose, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle, DialogTrigger } from "@/components/ui/dialog";
import type { MuseDiagnostic } from "./muse-register-api";

const ns = "museRegister.upstream";
const codeStyle = "min-w-0 overflow-auto whitespace-pre-wrap break-words p-3 font-mono text-xs leading-5 [overflow-wrap:anywhere]";

export function UpstreamButton({ diagnostic }: { diagnostic?: MuseDiagnostic }) {
  const { t } = useTranslation();
  const reply = diagnostic?.upstream;
  if (!reply) return null;
  const body = reply.format === "html" ? undefined : reply.body;
  const omitted = ["html", "empty", "large"].includes(reply.format) ? reply.format : "omitted";
  const format = reply.format === "other" && body ? t(ns + ".binary") : t(ns + ".formats." + reply.format);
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
          <DialogDescription className="sr-only">{t(ns + ".body")}</DialogDescription>
        </DialogHeader>
        {body ? (
          <div className="min-w-0 overflow-hidden rounded-lg border bg-muted/35">
            <div className="flex items-center justify-between gap-2 border-b bg-background px-3 py-1.5">
              <span className="text-sm font-medium">{t(ns + ".body")}</span>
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
