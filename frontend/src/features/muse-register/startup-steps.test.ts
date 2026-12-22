import assert from "node:assert/strict";
import { test } from "node:test";

import { startupSteps } from "./startup-steps.ts";

const starting = { startedAt: 100, observedAt: 500, proxyCheck: true, sent: false };
const failed = { startedAt: 100, finishedAt: 200, errorCode: "muse_proxy_probe_eof", name: "primary" };
const ready = { startedAt: 210, finishedAt: 260, sidChanged: true, name: "primary" };

test("a pending or failed proxy check never starts homepage, mail or authentication timers", () => {
  for (const state of [starting, { ...starting, proxyChecks: [failed], finishedAt: 205 },
    { ...starting, proxyChecks: [failed, { startedAt: 210, sidChanged: true }] }]) {
    const steps = startupSteps(state);
    assert.equal(steps[0].label, "probe");
    assert.deepEqual(steps.slice(-4).map((step) => step.start), [undefined, undefined, undefined, undefined]);
  }
});

test("each SID gets its own time and cause; only the successful probe opens Muse", () => {
  const steps = startupSteps({ ...starting, proxyChecks: [failed, ready], homeAt: 400, authReadyAt: 420, inboxReadyAt: 470, sendingAt: 471, finishedAt: 480, sent: true });
  assert.deepEqual(steps.map(({ label, start, end }) => [label, start, end]), [
    ["probe", 100, 200], ["probeSID", 210, 260], ["home", 260, 400],
    ["mail", 400, 470], ["auth", 400, 420], ["send", 471, 480],
  ]);
  assert.ok(steps[0].warning && !steps[1].warning);
  assert.equal(steps[0].errorCode, "muse_proxy_probe_eof");
  assert.equal(steps[1].name, "primary");
});

test("a homepage EOF and the next SID check are timed separately even with equal timestamps", () => {
  const steps = startupSteps({ ...starting, homeRetryAt: 210, homeRetryReason: "eof", sidChanged: true,
    proxyChecks: [{ startedAt: 100, finishedAt: 150 }, { ...ready, finishedAt: 210 }], homeAt: 300 });
  assert.deepEqual(steps.slice(0, 4).map(({ label, start, end }) => [label, start, end]), [
    ["probe", 100, 150], ["homeEOF", 150, 210], ["probeSID", 210, 210], ["reopenHome", 210, 300],
  ]);
  assert.equal(steps.length, 7);
});

test("backup proxy is not reported as a SID change", () => {
  const steps = startupSteps({ ...starting, proxyChecks: [failed, { ...ready, sidChanged: false, name: "second" }] });
  assert.equal(steps[1].label, "probeBackup");
  assert.equal(steps[1].name, "second");
  assert.equal(steps[2].start, 260);
});

test("direct and old combined homepage measurements retain their original meaning", () => {
  const direct = startupSteps({ ...starting, proxyCheck: false });
  assert.deepEqual(direct.slice(0, 2).map(({ label, start }) => [label, start]), [["home", 100], ["mail", 100]]);
  const legacy = startupSteps({ ...starting, homeRetryAt: 200, sidChanged: true, homeAt: 400 });
  assert.deepEqual(legacy.slice(0, 2).map(({ label, start }) => [label, start]), [["proxyTimeout", 100], ["retrySID", 200]]);
});

test("each probe retains its own measured exit, including before a homepage retry", () => {
  const checks = [
    { startedAt: 100, finishedAt: 150, exitIp: "2001:db8::5", country: "JP" },
    { ...ready, exitIp: "203.0.113.9", country: "SG" },
  ];
  const steps = startupSteps({ ...starting, proxyChecks: checks, homeAt: 280 });
  assert.deepEqual(steps.filter((s) => s.exitIp).map((s) => [s.exitIp, s.country]), [["2001:db8::5", "JP"], ["203.0.113.9", "SG"]]);
});
