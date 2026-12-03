import { test } from "node:test";
import assert from "node:assert/strict";
import type { Node } from "../api/types.ts";
import { applyTreeDeltas } from "./treedelta.ts";

test("applyTreeDeltas inserts nested puts and prunes empty parent directories on delete", () => {
  const start: Node = {
    name: "",
    dir: true,
    children: [
      {
        name: "nested",
        dir: true,
        children: [{ name: "only.md", size: 5, time: "2026-11-12T10:00:00Z" }],
      },
    ],
  };
  const next = applyTreeDeltas(start, [
    { path: "nested/only.md", op: "delete", time: "2026-11-12T10:01:00Z" },
    { path: "docs/guide.md", op: "put", size: 42, time: "2026-11-12T10:02:00Z" },
  ]);
  assert.equal(next.children?.length, 1);
  assert.equal(next.children?.[0]?.name, "docs");
  assert.equal(next.children?.[0]?.children?.[0]?.name, "guide.md");
  assert.equal(next.children?.[0]?.children?.[0]?.size, 42);
});

test("applyTreeDeltas shares untouched subtrees and skips empty/missing deletes", () => {
  const untouched: Node = {
    name: "alpha",
    path: "alpha",
    dir: true,
    children: [{ name: "a.md", path: "alpha/a.md", size: 10 }],
  };
  const docs: Node = {
    name: "docs",
    path: "docs",
    dir: true,
    children: [{ name: "b.md", path: "docs/b.md", size: 20 }],
  };
  const root: Node = { name: "", dir: true, children: [untouched, docs] };

  assert.equal(applyTreeDeltas(root, []), root);
  assert.equal(applyTreeDeltas(root, [{ path: "missing/file.md", op: "delete" }]), root);
  assert.equal(applyTreeDeltas(root, [{ path: "docs", op: "delete" }]), root);

  const updated = applyTreeDeltas(root, [{ path: "docs/a.md", op: "put", size: 99 }]);
  assert.notEqual(updated, root);
  assert.equal(updated.children?.find((c) => c.name === "alpha"), untouched);
  const nextDocs = updated.children?.find((c) => c.name === "docs");
  assert.notEqual(nextDocs, docs);
  assert.deepEqual(
    nextDocs?.children?.map((c) => c.name),
    ["a.md", "b.md"],
  );
  // Original tree untouched
  assert.deepEqual(
    docs.children?.map((c) => c.name),
    ["b.md"],
  );
});
