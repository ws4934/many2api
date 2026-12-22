import { test } from "node:test";
import assert from "node:assert/strict";
import { parseRegistrationView, serializeRegistrationView } from "./registration-view.ts";
import { restoreSlots, updateSlots } from "./task-slots.ts";
import { canAct } from "./task-actions.ts";

const registration = { type: "observe", slot: "register", id: "parent", kind: "register", accountId: 4, childId: "child" } as const;
const original = parseRegistrationView('{"sessionId":"parent","loginSessionId":"login","batchId":"batch"}');

test("a handoff keeps the parent and never reopens the same child after switching accounts or refreshing", () => {
  const refs = updateSlots(restoreSlots(original, null), registration);
  assert.equal(refs.register, "parent");
  assert.equal(refs.rebind, "child");
  assert.equal(refs.accountId, "4");
  const switched = updateSlots(refs, { type: "select", slot: "rebind", id: null, accountId: "6" });
  assert.equal(switched.rebind, null);
  assert.equal(switched.login, "login");
  assert.equal(switched.batch, "batch");
  assert.equal(updateSlots(switched, registration), switched);
  assert.equal(updateSlots(switched, { type: "observe", slot: "rebind", id: "child", accountId: 4 }), switched);
  const stored = serializeRegistrationView({ ...original, seenChildId: switched.seenChildId, rebindAccountId: switched.accountId });
  const restored = restoreSlots(parseRegistrationView(stored), "4");
  assert.equal(updateSlots(restored, registration).rebind, null);
});

test("account links and independent rebind tasks take precedence over a background follow-up", () => {
  const saved = { ...original, rebindSessionId: "different", rebindAccountId: "7" };
  assert.equal(updateSlots(restoreSlots(saved, null), registration).rebind, "different");
  const direct = updateSlots(restoreSlots(saved, "9"), registration);
  assert.equal(direct.rebind, null);
  assert.equal(direct.accountId, "9");
  const oldBinding = updateSlots(direct, { type: "observe", slot: "register", id: "parent", kind: "rebind", accountId: 4 });
  assert.equal(oldBinding.rebind, null);
  assert.equal(oldBinding.accountId, "9");
  const recent = updateSlots(direct, { type: "select", slot: "rebind", id: "recent" });
  assert.equal(recent.accountId, "");
  assert.equal(updateSlots(recent, { type: "observe", slot: "rebind", id: "recent", accountId: 8 }).accountId, "8");
});

test("late task responses do not replace newer tasks; a legacy shared ID moves to its own vacant slot", () => {
  const fresh = updateSlots(restoreSlots(original, null), { type: "select", slot: "register", id: "new" });
  assert.equal(updateSlots(fresh, registration), fresh);
  const mismatch = { type: "observe", slot: "register", id: "new", kind: "login" } as const;
  const fixed = updateSlots(fresh, mismatch);
  assert.equal(fixed.login, "login");
  assert.equal(fixed.register, null);
  const old = restoreSlots(parseRegistrationView('{"sessionId":"new"}'), null);
  assert.equal(updateSlots(old, mismatch).login, "new");
});

test("server actions control prompts, including explicit empty actions and older batch OTP support", () => {
  const item = { state: "awaiting_otp", index: 1 };
  assert.equal(canAct(item, "submit_otp"), true);
  assert.equal(canAct({ ...item, actions: [] }, "submit_otp"), false);
  assert.equal(canAct({ ...item, state: "awaiting_login" }, "approve_login"), false);
  const prompt = { state: "awaiting_login", actions: ["approve_login"] };
  assert.equal(canAct(prompt, "approve_login"), true);
  assert.equal(canAct(prompt, "cancel"), false);
  assert.equal(canAct({ state: "awaiting_otp", kind: "rebind" }, "resend"), false);
});
