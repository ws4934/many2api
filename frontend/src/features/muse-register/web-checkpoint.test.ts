import assert from "node:assert/strict";
import { test } from "node:test";

import { metaCheckpointUrl } from "./web-checkpoint.ts";

const page = "https://auth.meta.com/checkpoints/12345678901234567890/";
const reply = (checkpoint_url: unknown) => JSON.stringify({ type: "checkpointRequired", status: 403, checkpoint_url });

test("web verification preserves the official URL and the full numeric identifiers", () => {
  for (const url of [page, page + "?source_app_id=90071992547409937"]) {
    assert.equal(metaCheckpointUrl(reply(url)), url);
  }
});

test("do not turn arbitrary diagnostics, redirect targets or malformed data into links", () => {
  for (const url of [null, 1, {}, "javascript:alert(1)", page.replace("https:", "http:"), page.replace(".com/", ".com.example.org/"),
    page.replace(".com/", ".com@example.org/"), page + "?next=https://example.org", page + "?source_app_id=1&next=x",
    page + "../login", page + "#other", page.replace("/12345678901234567890/", "/not-a-number/")]) {
    assert.equal(metaCheckpointUrl(reply(url)), undefined);
  }
  for (const body of [undefined, "", "not JSON", "null", JSON.stringify({ checkpoint_url: page })]) {
    assert.equal(metaCheckpointUrl(body), undefined);
  }
});
