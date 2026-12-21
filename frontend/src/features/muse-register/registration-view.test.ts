import assert from "node:assert/strict";
import { test } from "node:test";

import { parseRegistrationView, serializeRegistrationView } from "./registration-view.ts";

test("restore selections and task references without persisting form secrets", () => {
  const marker = "sensitive-test-data";
  const draft = { provider: "omnimail" as const, country: "SG", domain: "example.org", deleteOld: true, email: marker, mailbox: marker };
  const input = {
    mode: "batch" as const, proxyProfileId: "9", poolId: "7", rebindNodeId: "10", rebindAccountId: "19",
    followUpDraft: draft, rebindDraft: { ...draft, domain: "" }, autoRebind: true, usePool: true,
    registerInvite: "none" as const, batchInvite: "custom" as const, sessionId: "session-1", batchId: "batch-2",
    otp: marker, batchLines: marker, inviteCodes: [marker], url: marker, firstName: marker, dateOfBirth: marker,
  };
  const serialized = serializeRegistrationView(input);
  assert(!serialized.includes(marker));
  const saved = parseRegistrationView(serialized);
  assert.equal(saved.mode, "batch");
  assert.equal(saved.proxyProfileId, "9");
  assert.equal(saved.sessionId, "session-1");
  assert.equal(saved.batchId, "batch-2");
  assert.equal(saved.poolId, "7");
  assert.equal(saved.rebindDraft?.domain, "");
  assert.deepEqual(saved.followUpDraft, { provider: "omnimail", domain: "example.org", country: "SG", deleteOld: true });
});

test("invalid storage and untrusted ids cannot start an operation or change the request path", () => {
  const defaults = parseRegistrationView(null);
  assert.equal(defaults.autoRebind, false);
  assert.equal(defaults.poolId, "auto");
  assert.equal(defaults.mode, "register");
  assert.equal(defaults.registerInvite, "global");
  for (const raw of ["{", "null", "[]", '{"mode":"invalid","sessionId":"..","batchId":"a/b","poolId":0}']) {
    assert.deepEqual(parseRegistrationView(raw), defaults);
  }
});
