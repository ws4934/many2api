import { restoreTaskIds, type parseRegistrationView } from "./registration-view.ts";

type SavedView = ReturnType<typeof parseRegistrationView>;
export type Slot = keyof ReturnType<typeof restoreTaskIds>;
export type TaskTab = Slot | "batch";

export function isSlot(kind: string): kind is Slot {
  return kind === "register" || kind === "login" || kind === "rebind";
}

export function restoreSlots(saved: SavedView, accountId: string | null) {
  const ids = restoreTaskIds(saved);
  if (accountId !== null && accountId !== saved.rebindAccountId) ids.rebind = null;
  return {
    ...ids, batch: saved.batchId, accountId: accountId ?? saved.rebindAccountId,
    seenChildId: saved.seenChildId ?? null,
  };
}

type Slots = ReturnType<typeof restoreSlots>;
export type SlotUpdate =
  | { type: "select"; slot: TaskTab; id: string | null; accountId?: string }
  | { type: "observe"; slot: Slot; id: string; kind?: string; accountId?: number; childId?: string };

// Tracks references only. The backend owns the execution and available actions.
export function updateSlots(slots: Slots, update: SlotUpdate): Slots {
  const { slot, id } = update;
  if (update.type === "select") {
    if (slot !== "rebind") return { ...slots, [slot]: id };
    // A recent task may belong to another account. Don't display a stale
    // draft while its owner is loading. Clearing a task keeps the selection.
    return { ...slots, rebind: id, accountId: update.accountId ?? (id ? "" : slots.accountId) };
  }

  if (slots[slot] !== id) return slots; // a stale response after switching tasks
  const { kind, childId, accountId } = update;
  if (kind && kind !== slot && isSlot(kind)) {
    // Repair legacy shared references, never displacing an explicit selection.
    const target = { ...slots, [slot]: null };
    const differentAccount = kind === "rebind" && slots.accountId && slots.accountId !== String(accountId);
    if (!slots[kind] && !differentAccount) target[kind] = id;
    return target;
  }
  if (slot === "rebind" && accountId && String(accountId) !== slots.accountId) {
    return { ...slots, accountId: String(accountId) };
  }
  if (slot === "register" && childId && childId !== id && slots.seenChildId !== childId) {
    // Attach a child once only. Selecting a different account, closing the
    // child, or refreshing an expired child must not silently reopen it.
    const next = { ...slots, seenChildId: childId };
    if (slots.rebind || (slots.accountId && slots.accountId !== String(accountId))) return next;
    return { ...next, rebind: childId, accountId: accountId ? String(accountId) : "" };
  }
  return slots;
}
