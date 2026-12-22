import { useIsMutating, useMutation, useQueryClient } from "@tanstack/react-query";
import { useTranslation } from "react-i18next";
import { toast } from "sonner";
import {
  cancelMuseLogin, cancelMuseRegistration, continueMuseRegistrationLogin,
  resendMuseLoginOTP, resendMuseRegistrationOTP, selectMuseAccount,
  submitMuseLoginOTP, submitMuseRegistrationOTP,
  type MuseBatchItemDTO, type MuseRegistrationSessionDTO,
} from "./muse-register-api";
import { privateMutation } from "./queries";
import { canAct, type TaskCommand } from "./task-actions";
import { cacheSession } from "./use-task-tracking";

type CommandContext =
  | { source: "page"; login: boolean }
  | { source: "dialog"; accountId: string }
  | { source: "batch"; id: string };

type Request = { id: string; login: boolean; command: TaskCommand };

// Capture the ID and route when the user clicks; never read the current tab
// later inside an async callback.
function execute({ id, login, command }: Request) {
  switch (command.action) {
    case "approve_login": return continueMuseRegistrationLogin(id);
    case "select_account": return selectMuseAccount(id, login, command.metaAccountId);
    case "submit_otp": return (login ? submitMuseLoginOTP : submitMuseRegistrationOTP)(id, command.code);
    case "resend": return (login ? resendMuseLoginOTP : resendMuseRegistrationOTP)(id);
    case "cancel": return (login ? cancelMuseLogin : cancelMuseRegistration)(id);
  }
}

export function useTaskCommand(task: MuseRegistrationSessionDTO | MuseBatchItemDTO | undefined, context: CommandContext) {
  const { t } = useTranslation();
  const client = useQueryClient();
  const batchId = context.source === "batch" ? context.id : undefined;
  // Subscribe to this task's in-flight command even after leaving the
  // tab and coming back. Other tabs remain interactive in the meantime.
  const mutationKey = ["muse-command", context.source, batchId, task?.sessionId];
  const submitting = useIsMutating({ mutationKey, exact: true }) > 0;
  const mutation = useMutation({
    ...privateMutation,
    mutationKey,
    mutationFn: execute,
    onSuccess: (data, { command }) => {
      cacheSession(client, data);
      if (context.source === "batch") return;
      if (data.bindingReview) toast.warning(t("museRegister.bindingReviewHelp"));
      else if ((data.state === "done" || data.registrationResult === "checkpoint") && data.registrationResult && data.registrationResult !== "success") {
        toast.info(t(`museRegister.records.status.${data.registrationResult}`));
      } else if (data.state === "done") {
        if (context.source === "dialog") {
          if (data.result?.accountId === Number(context.accountId)) toast.success(t("accounts.muse.reloginDone"));
        } else {
          toast.success(t(data.kind === "rebind" ? "museRegister.rebindDone" : data.result?.existing ? "museRegister.loginSaved" : "museRegister.done"));
        }
      } else if (data.state === "cancelled") toast.success(t(data.kind === "login" ? "museRegister.states.cancelled" : "museRegister.cancelled"));
      else if (data.state === "failed" || data.state === "blocked" || data.errorMessage) {
        toast.error(data.kind === "login" && data.errorCode === "account_not_found" ? t("museRegister.domainNotFound") : data.errorMessage || t("museRegister.failed"));
      } else if (command.action === "resend" && (data.state === "awaiting_otp" || data.state === "auto_waiting")) {
        if (data.startup?.dispatchPending) toast.info(t("museRegister.startup.accepted"));
        else toast.success(t("museRegister.resent"));
      }
    },
    onError: (err: Error) => toast.error(err.message),
    onSettled: () => {
      if (batchId) return client.invalidateQueries({ queryKey: ["muse-batch", batchId], exact: true });
    },
  });
  function run(command: TaskCommand) {
    if (!task?.sessionId || !canAct(task, command.action) || client.isMutating({ mutationKey, exact: true })) return;
    const login = context.source === "dialog" || (context.source === "page" && context.login);
    mutation.mutate({ id: task.sessionId, login, command }, { onSettled: mutation.reset });
  }
  return { run, submitting, pending: submitting && mutation.variables?.command.action === "submit_otp" };
}
