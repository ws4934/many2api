import { ChevronRight } from "lucide-react";
import { useTranslation } from "react-i18next";

import { formatCompactDateTime } from "@/shared/lib/format";
import type { VideoResponse } from "./system-logs-model";

function displayBody(body: string) {
  // Do not round large upstream IDs when formatting an error.
  if (!/^\s*[{[]/.test(body) || /\d{16}/.test(body)) return body;
  try { return JSON.stringify(JSON.parse(body), null, 2); }
  catch { return body; }
}

export function VideoResponses({ responses }: { responses: VideoResponse[] }) {
  const { t, i18n } = useTranslation();
  return <section className="min-w-0 space-y-2">
    <h3 className="text-sm font-medium">{t("systemLogs.upstream.title")} <span className="text-muted-foreground">({responses.length})</span></h3>
    {!responses.length ? <p className="text-sm text-muted-foreground">{t("systemLogs.upstream.missing")}</p> :
      <div className="divide-y rounded-lg border">
        {responses.map((response, index) => <details key={response.logIds[0]} open={index === 0} className="group/response">
          <summary className="flex cursor-pointer list-none flex-wrap items-center gap-2 px-3 py-2.5 text-sm hover:bg-secondary/40">
            <ChevronRight className="size-4 text-muted-foreground group-open/response:rotate-90" />
            <span>{t(`systemLogs.upstream.stages.${response.stage}`, { defaultValue: response.stage })}</span>
            <span className={response.status >= 400 ? "font-mono text-destructive" : "font-mono"}>HTTP {response.status}</span>
            <span className="break-all font-mono text-xs">{response.method} {response.path}</span>
            {response.incomplete && <span className="text-xs text-amber-700 dark:text-amber-300">{t("systemLogs.upstream.incomplete")}</span>}
            <span className="ml-auto text-xs text-muted-foreground">#{response.logIds[0]}</span>
          </summary>
          <div className="min-w-0 space-y-2 px-3 pb-3">
            <pre className="max-h-72 overflow-auto whitespace-pre-wrap rounded-md bg-secondary/50 p-3 font-mono text-[13px] leading-5 [overflow-wrap:anywhere]">{displayBody(response.body) || t("systemLogs.upstream.empty")}</pre>
            <details className="text-xs text-muted-foreground">
              <summary className="cursor-pointer">{t("systemLogs.upstream.headers")} · {formatCompactDateTime(response.createdAt, i18n.language)} · {response.stage}</summary>
              <pre className="mt-2 whitespace-pre-wrap font-mono leading-5 text-foreground [overflow-wrap:anywhere]">{JSON.stringify(response.headers, null, 2)}</pre>
            </details>
          </div>
        </details>)}
      </div>}
  </section>;
}
