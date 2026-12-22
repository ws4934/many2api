import assert from "node:assert/strict";
import { test } from "node:test";
import { beginStart } from "./start-request.ts";

test("unacknowledged starts reuse a key without blocking other tasks", () => {
  const first = beginStart("register");
  const retry = beginStart("register");
  assert.equal(first.key, retry.key);
  assert.notEqual(beginStart("login").key, retry.key);
  assert.notEqual(beginStart("rebind:4").key, beginStart("rebind:5").key);
  retry.finish();
  const next = beginStart("register");
  assert.notEqual(first.key, next.key);
  first.finish();
  assert.equal(beginStart("register").key, next.key);
  next.finish();
});
