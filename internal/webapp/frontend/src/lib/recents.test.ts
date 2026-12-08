import { test } from "node:test";
import assert from "node:assert/strict";
import { liveRecents, parseRecents, pushRecent } from "./recents.ts";

test("a reopened file moves to the front without a duplicate", () => {
  const a = pushRecent(pushRecent(pushRecent([], "a.md", 1), "b.md", 2), "a.md", 3);
  assert.deepEqual(a, [
    { path: "a.md", at: 3 },
    { path: "b.md", at: 2 },
  ]);
});

test("the list is capped", () => {
  let l: { path: string; at: number }[] = [];
  for (let i = 0; i < 20; i++) l = pushRecent(l, "f" + i, i, 5);
  assert.equal(l.length, 5);
  assert.equal(l[0].path, "f19");
});

test("garbage in storage reads as nothing", () => {
  assert.deepEqual(parseRecents("{"), []);
  assert.deepEqual(parseRecents('{"a":1}'), []);
  assert.deepEqual(parseRecents('[{"path":"x"},{"path":"y","at":2},null]'), [{ path: "y", at: 2 }]);
});

test("liveRecents keeps only entries confirmed live and excludes conflict copies", () => {
  const list = [
    { path: "live.md", at: 4 },
    { path: "live.md.bdrive-conflict-mac-20260101T000000Z", at: 3 },
    { path: "deleted.md", at: 2 },
    { path: "constructor", at: 1 },
  ];
  assert.deepEqual(liveRecents(list, undefined), []);
  assert.deepEqual(
    liveRecents(list, {
      "live.md": { live: true },
      "live.md.bdrive-conflict-mac-20260101T000000Z": { live: true },
      "deleted.md": { live: false },
    }).map((r) => r.path),
    ["live.md"],
  );
});
