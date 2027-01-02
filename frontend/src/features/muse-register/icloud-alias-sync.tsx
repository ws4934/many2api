import { useMutation, useQuery, useQueryClient } from "@tanstack/react-query";
import { RefreshCw } from "lucide-react";
import { useTranslation } from "react-i18next";
import { toast } from "sonner";

import { Button } from "@/components/ui/button";
import { Spinner } from "@/components/ui/spinner";
import { getICloudAliasCounts, syncICloudAliases } from "./muse-register-api";

const queryKey = ["muse-email-pool", "icloud-counts"];

// The alias inventory is shared by Muse rebinding and ChatGPT registration.
export function ICloudAliasSync() {
  const { t } = useTranslation();
  const client = useQueryClient();
  const counts = useQuery({ queryKey, queryFn: ({ signal }) => getICloudAliasCounts(signal), retry: false });
  const sync = useMutation({
    mutationFn: syncICloudAliases,
    retry: false,
    onSuccess: (result) => {
      toast.success(t("icloudAliases.synced", { added: result.added, removed: result.removed }));
      void client.invalidateQueries({ queryKey });
    },
  });
  const error = sync.error ?? counts.error;
  return (
    <div className="space-y-1">
      <div className="flex flex-wrap items-center gap-2 text-xs text-muted-foreground">
        {counts.data ? <span>{t("icloudAliases.counts", counts.data)}</span> : null}
        <Button type="button" variant="outline" size="sm" className="h-7 text-xs" disabled={sync.isPending} onClick={() => sync.mutate()}>
          {sync.isPending ? <Spinner /> : <RefreshCw />}{t("icloudAliases.sync")}
        </Button>
      </div>
      {error ? <p role="alert" className="break-all text-xs text-destructive">{error.message}</p> : null}
    </div>
  );
}
