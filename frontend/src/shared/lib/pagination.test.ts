import assert from "node:assert/strict";
import { test } from "node:test";

import { clampPage } from "./pagination.ts";

test("when results shrink use the last available page, or the first page if empty", () => {
  assert.equal(clampPage(2, 19, 20), 1);
  assert.equal(clampPage(3, 40, 20), 2);
  assert.equal(clampPage(3, 41, 20), 3);
  assert.equal(clampPage(2, 0, 20), 1);
  assert.equal(clampPage(1, 100, 20), 1);
});
