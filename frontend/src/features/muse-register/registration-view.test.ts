import assert from "node:assert/strict";
import { test } from "node:test";

import { restoreTaskIds, parseRegistrationView, serializeRegistrationView } from "./registration-view.ts";

test("restore selections and task references without persisting form secrets", () => {
  const marker = "sensitive-test-data";
  const draft = { provider: "omnimail" as const, country: "SG", domain: "example.org", deleteOld: true, email: marker, mailbox: marker };
  const input = {
    mode: "batch" as const, proxyProfileId: "9", autoRotateProxy: true, backupProxyIds: ["3", "4"], poolId: "7", rebindNodeId: "10", rebindAccountId: "19",
    followUpDraft: draft, rebindDraft: { ...draft, domain: "" }, autoRebind: true, usePool: true,
    registerInvite: "none" as const, batchInvite: "custom" as const, sessionId: "session-1", batchId: "batch-2",
    otp: marker, batchLines: marker, inviteCodes: [marker], url: marker, firstName: marker, dateOfBirth: marker,
  };
  const serialized = serializeRegistrationView(input);
  assert(!serialized.includes(marker));
  const saved = parseRegistrationView(serialized);
  assert.equal(saved.mode, "batch");
  assert.equal(saved.proxyProfileId, "9");
  assert.equal(saved.autoRotateProxy, true);
  assert.deepEqual(saved.backupProxyIds, ["3", "4"]);
  assert.equal(saved.sessionId, "session-1");
  assert.equal(saved.batchId, "batch-2");
  assert.equal(saved.poolId, "7");
  assert.equal(saved.rebindDraft?.domain, "");
  assert.deepEqual(saved.followUpDraft, { provider: "omnimail", domain: "example.org", country: "SG", deleteOld: true });
});

test("invalid storage and untrusted ids cannot start an operation or change the request path", () => {
  const defaults = parseRegistrationView(null);
  assert.equal(defaults.autoRebind, false);
  assert.equal(defaults.autoRotateProxy, false);
  assert.equal(defaults.poolId, "auto");
  assert.equal(defaults.mode, "register");
  assert.equal(defaults.registerInvite, "global");
  for (const raw of ["{", "null", "[]", '{"mode":"invalid","sessionId":"..","batchId":"a/b","poolId":0}']) {
    assert.deepEqual(parseRegistrationView(raw), defaults);
  }
});

test("direct and legacy selections cannot opt into unrelated proxy profiles", () => {
  const direct = parseRegistrationView(JSON.stringify({ autoRotateProxy: true, backupProxyIds: ["3"] }));
  assert.equal(direct.autoRotateProxy, false);
  assert.deepEqual(direct.backupProxyIds, []);
  const legacy = parseRegistrationView(JSON.stringify({ proxyProfileId: "9", autoRotateProxy: true }));
  assert.equal(legacy.autoRotateProxy, false);
  const cleaned = parseRegistrationView(JSON.stringify({ proxyProfileId: "9", autoRotateProxy: true, backupProxyIds: ["9", "4", "4", "6"] }));
  assert.deepEqual(cleaned.backupProxyIds, ["4", "6"]);
  const malformed = parseRegistrationView(JSON.stringify({ proxyProfileId: "9", autoRotateProxy: true, backupProxyIds: ["../secret"] }));
  assert.equal(malformed.autoRotateProxy, false);
  assert.deepEqual(malformed.backupProxyIds, []);
});

test("an explicit empty backup selection survives refresh without persisting proxy secrets", () => {
  for (const mode of ["batch", "register"] as const) {
    const input = { ...parseRegistrationView(null), mode, proxyProfileId: "9", autoRotateProxy: true, backupProxyIds: [], proxyURL: "secret" };
    const raw = serializeRegistrationView(input);
    const saved = parseRegistrationView(raw);
    assert.equal(saved.autoRotateProxy, true);
    assert.deepEqual(saved.backupProxyIds, []);
    assert(!raw.includes("secret"));
    assert.equal(parseRegistrationView(serializeRegistrationView({ ...input, autoRotateProxy: false })).autoRotateProxy, false);
    assert.equal(parseRegistrationView(serializeRegistrationView({ ...input, backupProxyIds: ["9"] })).autoRotateProxy, false);
  }
});

test("review selections retain their operation and only a numeric mailbox reference", () => {
  const selected = { ...parseRegistrationView(null), poolId: "review:27" };
  assert.equal(parseRegistrationView(serializeRegistrationView(selected)).poolId, "review:27");
  for (const poolId of ["review:0", "review:mail@example.org", "review:../7"]) {
    assert.equal(parseRegistrationView(JSON.stringify({ poolId })).poolId, "auto");
  }
});

test("restore the domain login tab and task without persisting the login address", () => {
  const value = { ...parseRegistrationView(null), mode: "login" as const, sessionId: "login-1", loginEmail: "private@example.org" };
  const stored = serializeRegistrationView(value);
  assert(!stored.includes(value.loginEmail));
  assert.equal(parseRegistrationView(stored).mode, "login");
  assert.equal(parseRegistrationView(stored).sessionId, "login-1");
});

test("task slots remain separate across tab changes and legacy login migration", () => {
  const legacy = parseRegistrationView('{"mode":"login","sessionId":"old"}');
  assert.deepEqual(restoreTaskIds(legacy), { register: null, login: "old", rebind: null });
  for (const mode of ["register", "login", "rebind", "pool", "batch", "records", "stats"] as const) {
    const raw = serializeRegistrationView({ ...legacy, mode, sessionId: "A", loginSessionId: "B", rebindSessionId: "C" });
    assert.deepEqual(restoreTaskIds(parseRegistrationView(raw)), { register: "A", login: "B", rebind: "C" });
  }
});

test("login SID retry is separate from registration failover and requires a selected proxy", () => {
  const base = parseRegistrationView(null);
  const enabled = parseRegistrationView(serializeRegistrationView({ ...base, proxyProfileId: "9", retryLoginSid: true }));
  assert.equal(enabled.retryLoginSid, true);
  assert.equal(enabled.autoRotateProxy, false);
  assert.equal(parseRegistrationView(serializeRegistrationView({ ...enabled, proxyProfileId: "" })).retryLoginSid, false);
  assert.equal(parseRegistrationView('{"proxyProfileId":"3","autoRotateProxy":true,"backupProxyIds":[]}').retryLoginSid, false);
});
