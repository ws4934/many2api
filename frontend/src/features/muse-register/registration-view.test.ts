import assert from "node:assert/strict";
import { test } from "node:test";

import { parseRegistrationView, serializeRegistrationView } from "./registration-view.ts";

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
