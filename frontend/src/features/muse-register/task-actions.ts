export type TaskCommand =
  | { action: "approve_login" | "resend" | "cancel" }
  | { action: "select_account"; metaAccountId: string }
  | { action: "submit_otp"; code: string };

type Action = TaskCommand["action"];

// During a rolling upgrade only older responses omit actions. An explicit
// empty list is authoritative even if the phase usually accepts input.
export function canAct(task: { actions?: string[]; state: string; kind?: string; index?: number }, action: Action) {
  if (task.actions) return task.actions.includes(action);
  // Older batch responses only supported the manual OTP prompt.
  if (task.index !== undefined) return task.state === "awaiting_otp" && action === "submit_otp";
  const code = task.state === "awaiting_otp" || task.state === "auto_waiting";
  switch (action) {
    case "approve_login": return task.state === "awaiting_login";
    case "select_account": return task.state === "awaiting_account_selection";
    case "submit_otp": return code;
    case "resend": return code && task.kind !== "rebind";
    case "cancel": return code || ["starting", "awaiting_login", "awaiting_account_selection", "rebind_pending"].includes(task.state);
  }
}
