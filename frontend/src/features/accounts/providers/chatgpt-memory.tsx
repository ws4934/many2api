import { useMutation } from "@tanstack/react-query";
import { BrainCircuit, RefreshCw, Trash2 } from "lucide-react";
import { useState } from "react";
import { useTranslation } from "react-i18next";

import { Button } from "@/components/ui/button";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { DropdownMenuItem } from "@/components/ui/dropdown-menu";
import { accountTaskKey, type AccountUIContext, type ProviderAccountUI } from "../account-ui";
import { manageMemory, type AccountDTO, type MemoryAction, type MemoryState } from "../accounts-api";
import { accountDisplayName } from "../account-identity";
import { formatDateTime } from "@/shared/lib/format";
import { AccountTypeText } from "../account-cells";

const key = "accounts.chatgpt.memory";
function status(state?: MemoryState) {
  return state?.enabled == null ? "unknown" : state.enabled ? "enabled" : "disabled";
}

function AccountPlan({ account }: { account: AccountDTO }) {
  const { t } = useTranslation();
  const plan = account.plan?.trim() || "-";
  return <div className="flex flex-col items-center gap-0.5">
    <AccountTypeText label={plan.charAt(0).toUpperCase() + plan.slice(1)} variant={plan === "-" ? "muted" : plan.toLowerCase() === "free" ? "free" : "default"} />
    <span className="text-xs text-muted-foreground">{t(`${key}.${status(account.memory)}`)}</span>
  </div>;
}

type Outcome = { id: string; state?: MemoryState; issue?: string };

function MemoryDialog({ ctx, ids, account }: { ctx: AccountUIContext; ids: string[]; account?: AccountDTO }) {
  const { t, i18n } = useTranslation();
  const [confirm, setConfirm] = useState<MemoryAction>();
  const [completed, setCompleted] = useState(0);
  const [state, setState] = useState(account?.memory);
  const task = useMutation({
    mutationKey: accountTaskKey,
    retry: false,
    mutationFn: async (action: MemoryAction) => {
      const results: Outcome[] = [];
      const queue = ids.values();
      async function worker() {
        for (const id of queue) {
          try {
            const observed = await manageMemory(id, action);
            const verified = action === "clear" ? observed.clearStatus === "verified"
              : action === "check" ? observed.enabled != null && observed.clearStatus !== "pending"
                : observed.enabled === (action === "enable");
            results.push({ id, state: observed, issue: verified ? undefined : t(`${key}.pending`) });
          } catch (error) {
            results.push({ id, issue: error instanceof Error ? error.message : t(`${key}.failed`) });
          }
          setCompleted(results.length);
        }
      }
      await Promise.all(Array.from({ length: Math.min(ids.length, 3) }, worker));
      return results;
    },
    onSuccess: (results) => {
      if (ids.length === 1 && results[0].state) setState(results[0].state);
      ctx.invalidate();
    },
  });
  const run = (action: MemoryAction) => {
    setCompleted(0);
    setConfirm(undefined);
    task.mutate(action);
  };
  const issues = task.data?.filter((item) => item.issue) ?? [];
  const disabled = ctx.pending || task.isPending;
  return <Dialog open onOpenChange={(open) => { if (!open && !task.isPending) ctx.closeTask(); }}>
    <DialogContent className="sm:max-w-lg">
      <DialogHeader>
        <DialogTitle>{t(`${key}.title`)}</DialogTitle>
        <DialogDescription className="break-words">{account ? accountDisplayName(account) : t("common.selectedCount", { count: ids.length })} · {t(`${key}.scope`)}</DialogDescription>
      </DialogHeader>
      {account && <div className="space-y-1 text-sm">
        <p className="font-medium">{t(`${key}.${status(state)}`)}</p>
        <div className="text-xs text-muted-foreground space-y-1">
          {state?.checkedAt && <p>{t(`${key}.checked`)} · {formatDateTime(state.checkedAt, i18n.language)}</p>}
          {state?.clearAttemptAt && <p>{t(`${key}.clear`)} · {formatDateTime(state.clearAttemptAt, i18n.language)} · {t(`${key}.${state.clearStatus}`)}</p>}
          {state?.clearedAt && <p>{t(`${key}.lastClear`)} · {formatDateTime(state.clearedAt, i18n.language)}</p>}
        </div>
      </div>}
      {confirm ? <>
        <p className="text-sm leading-relaxed">{t(`${key}.${confirm}Confirm`, { count: ids.length })}</p>
        <div className="max-h-24 overflow-auto break-all text-xs text-muted-foreground">{ids.map((id) => "#"+id).join(", ")}</div>
        <DialogFooter>
          <Button variant="secondary" onClick={() => setConfirm(undefined)}>{t("common.cancel")}</Button>
          <Button variant={confirm === "clear" ? "destructive" : "default"} disabled={disabled} onClick={() => run(confirm)}>{t(`${key}.${confirm}`)}</Button>
        </DialogFooter>
      </> : <>
        <div className="flex flex-wrap gap-2">
          <Button size="sm" variant="secondary" disabled={disabled} onClick={() => run("check")}><RefreshCw />{t(`${key}.check`)}</Button>
          {(["enable","disable"] as const).map((action) => <Button key={action} size="sm" variant="outline" disabled={disabled || (account && state?.enabled === (action === "enable"))} onClick={() => setConfirm(action)}>{t(`${key}.${action}`)}</Button>)}
        </div>
        {task.isPending && <p role="status" className="text-sm">{completed} / {ids.length}</p>}
        {task.data && <div role="status" className="text-sm">
          <p>{t(`${key}.verified`)} {ids.length - issues.length} / {ids.length}</p>
          <div className="max-h-40 overflow-auto text-xs text-muted-foreground">{issues.map((item) => <p key={item.id}>#{item.id} · {item.issue}</p>)}</div>
        </div>}
        <div className="flex items-center justify-between gap-3 border-t pt-3">
          <span className="text-xs text-muted-foreground">{t(`${key}.warning`)}</span>
          <Button size="sm" variant="ghost" className="text-destructive" disabled={disabled} onClick={() => setConfirm("clear")}><Trash2 />{t(`${key}.clear`)}</Button>
        </div>
      </>}
    </DialogContent>
  </Dialog>;
}

export const memoryUI: Partial<ProviderAccountUI> = {
  TypeCell: AccountPlan,
  filters: (t) => [{ id: "memory", label: t(`${key}.title`), options: ["enabled","disabled","unknown"].map((value) => ({value,label:t(`${key}.${value}`)})) }],
  RowMenuItems: function RowAction({account,ctx}) {
    const {t} = useTranslation();
    return <DropdownMenuItem disabled={ctx.pending || account.authStatus !== "active"} onClick={() => ctx.openTask({kind:"memory", targets:[account.id], account})}><BrainCircuit />{t(`${key}.title`)}</DropdownMenuItem>;
  },
  BulkActions: function SelectedAction({targets,ctx}) {
    const {t} = useTranslation();
    return targets === "all" ? null : <Button size="sm" variant="secondary" disabled={ctx.pending} onClick={() => ctx.openTask({kind:"memory", targets})}><BrainCircuit />{t(`${key}.title`)}</Button>;
  },
  Dialogs: ({ctx}) => ctx.task?.kind==="memory" && ctx.task.targets!=="all" ? <MemoryDialog ctx={ctx} ids={ctx.task.targets} account={ctx.task.account}/> : null,
};
