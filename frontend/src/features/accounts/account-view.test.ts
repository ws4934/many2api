import assert from "node:assert/strict";
import { test } from "node:test";

import { preferredOption } from "../../shared/lib/admin-preferences.ts";
import { defaultView, parseMuseView } from "./account-view.ts";

test("an available channel in the URL takes priority over the remembered channel", () => {
  const ids = ["grok_build", "muse"];
  assert.equal(preferredOption(ids, "muse", "grok_build"), "muse");
  assert.equal(preferredOption(ids, "removed", "muse"), "muse");
  assert.equal(preferredOption(ids, null, "removed"), "grok_build");
});

test("the local Muse view admits only display fields and values the controls support", () => {
  const view = { statusFilter: "active", pageSize: 100, sort: { field: "name", order: "asc" } };
  assert.deepEqual(parseMuseView(JSON.stringify({ ...view, search: "query", selection: ["1"] })), view);
  for (const statusFilter of ["museGranted", "museWaitlist", "museVerification", "museBlocked", "museUnchecked"]) {
    assert.equal(parseMuseView(JSON.stringify({ ...view, statusFilter })).statusFilter, statusFilter);
  }
  for (const invalid of [{ pageSize: 0 }, { statusFilter: "other" }, { sort: { field: "email", order: "asc" } }]) {
    assert.deepEqual(parseMuseView(JSON.stringify({ ...view, ...invalid })), defaultView);
  }
  assert.deepEqual(parseMuseView("{"), defaultView);
});
