import { FileJson2 } from "lucide-react";
import { useTranslation } from "react-i18next";

import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Dialog, DialogClose, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle, DialogTrigger } from "@/components/ui/dialog";
import type { MuseDiagnostic } from "./muse-register-api";

const ns = "museRegister.upstream";

export function UpstreamButton({ diagnostic }: { diagnostic?: MuseDiagnostic }) {
  const { t } = useTranslation();
  const reply = diagnostic?.upstream;
  if (!reply) return null;
  const omitted = ["html", "empty", "large"].includes(reply.format) ? reply.format : "omitted";
  return (
    <Dialog>
      <DialogTrigger asChild>
        <Button variant="outline" size="sm" type="button" className="h-7 gap-1.5 bg-background px-2 text-xs font-medium text-foreground">
          <FileJson2 className="size-3.5" />{t(ns + ".view")}
        </Button>
      </DialogTrigger>
      <DialogContent className="max-h-[85dvh] overflow-y-auto sm:max-w-md">
        <DialogHeader className="pr-6 text-left">
          <DialogTitle>{t(ns + ".title")}</DialogTitle>
          <DialogDescription>{t(ns + ".help")}</DialogDescription>
        </DialogHeader>
        <div className="flex flex-wrap items-center gap-2">
          <Badge variant={reply.status >= 400 ? "destructive" : "secondary"}>HTTP {reply.status}</Badge>
          <span className="text-xs text-muted-foreground">{t(ns + ".formats." + reply.format)}</span>
        </div>
        {reply.location && (
          <div className="min-w-0 space-y-1.5 rounded-lg border bg-muted/50 p-3">
            <p className="text-xs text-muted-foreground">{t(ns + ".location")}</p>
            <code className="block break-all text-sm leading-5" dir="ltr">{reply.location}</code>
          </div>
        )}
        {(reply.message || !reply.location) && (
          <div className="min-w-0 space-y-1.5 rounded-lg border bg-muted/50 p-3">
            <p className="text-xs text-muted-foreground">{t(ns + ".message")}</p>
            <p className="break-words text-sm leading-6 [overflow-wrap:anywhere]">{reply.message || t(ns + "." + omitted)}</p>
          </div>
        )}
        {(reply.code || diagnostic.errorCode) && (
          <dl className="grid min-w-0 grid-cols-[auto_minmax(0,1fr)] gap-x-4 gap-y-2 text-xs leading-5">
            {reply.code && <><dt className="text-muted-foreground">{t(ns + ".code")}</dt><dd className="break-all font-mono">{reply.code}</dd></>}
            {diagnostic.errorCode && <><dt className="text-muted-foreground">{t(ns + ".local")}</dt><dd className="break-all font-mono">{diagnostic.errorCode}</dd></>}
          </dl>
        )}
        <DialogFooter>
          <DialogClose asChild><Button type="button">{t("common.close")}</Button></DialogClose>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
