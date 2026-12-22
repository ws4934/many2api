type Action = "approve_login" | "select_account" | "submit_otp" | "resend" | "cancel";

// During a rolling upgrade only older responses omit actions. An explicit
// empty list is authoritative even if the phase usually accepts input.
export function canAct(task: { actions?: string[]; state: string; kind?: string }, action: Action) {
  if (task.actions) return task.actions.includes(action);
  const code = task.state === "awaiting_otp" || task.state === "auto_waiting";
  switch (action) {
    case "approve_login": return task.state === "awaiting_login";
    case "select_account": return task.state === "awaiting_account_selection";
    case "submit_otp": return code;
    case "resend": return code && task.kind !== "rebind";
    case "cancel": return code || ["starting", "awaiting_login", "awaiting_account_selection", "rebind_pending"].includes(task.state);
  }
}
