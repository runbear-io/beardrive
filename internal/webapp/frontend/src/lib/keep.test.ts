import { test } from "node:test";
import assert from "node:assert/strict";
import { pinnedBy } from "./keep.ts";

// The cases Go's Lazy.IsPinned answers (internal/config/project.go).
test("pinnedBy mirrors Lazy.IsPinned", () => {
  assert.equal(pinnedBy(["docs"], "docs/big.md"), true);
  assert.equal(pinnedBy(["docs/"], "docs/big.md"), true);
  assert.equal(pinnedBy(["/docs"], "docs/big.md"), true); // hand-edited
  assert.equal(pinnedBy(["/docs/big.md"], "docs/big.md"), true);
  assert.equal(pinnedBy([""], "docs/big.md"), true); // the root
  assert.equal(pinnedBy(["/"], "docs/big.md"), true);
  assert.equal(pinnedBy(["."], "docs/big.md"), true);
  assert.equal(pinnedBy(["doc"], "docs/big.md"), false);
  assert.equal(pinnedBy(["docs/b"], "docs/big.md"), false);
  assert.equal(pinnedBy([], "docs/big.md"), false);
});
