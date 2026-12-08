import { test } from "node:test";
import assert from "node:assert/strict";
import { toCompletionMatchPairs } from "./cm-slash.ts";

test("toCompletionMatchPairs maps full-path search ranges into basename match pairs (INV-18)", () => {
  assert.deepEqual(toCompletionMatchPairs("guide", "docs/sub/guide.md", [[0, 4], [9, 12], [13, 14]]), [
    0,
    3,
    4,
    5,
  ]);
  assert.deepEqual(toCompletionMatchPairs("index", "index.md", [[0, 5]]), [0, 5]);
  assert.deepEqual(toCompletionMatchPairs("index", "index.md", undefined), []);
});
