// Run with `npm test` (node's built-in runner; node >= 23 strips the types).
// Excluded from tsconfig's include — it imports node: builtins, which the
// app's DOM-only lib set does not know about.
import { test } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { parseConflict, conflictName, conflictSlug, conflictCopyLine } from "./conflict.ts";

// The slug fixture Go pins too (internal/journal ConflictSlug, webapp
// conflictPath): one rule for every conflict copy's <who>.
test("conflictSlug matches the Go slug on the shared fixture", () => {
  const f = JSON.parse(
    readFileSync(new URL("../../../../journal/testdata/conflict_slugs.json", import.meta.url), "utf8"),
  ) as { cases: { name: string; slug: string }[] };
  assert.ok(f.cases.length > 5);
  for (const c of f.cases) {
    assert.equal(conflictSlug(c.name), c.slug, JSON.stringify(c.name));
    if (c.slug) {
      const name = conflictName("plan.md", c.name, new Date(Date.UTC(2026, 11, 20, 1, 2, 3)));
      assert.equal(name, `plan.bdrive-conflict-${c.slug}-20261220T010203Z.md`);
      assert.equal(parseConflict(name)?.device, c.slug);
    }
  }
});

test("parses the original, the device and the moment out of the name", () => {
  const c = parseConflict("notes/plan.md.bdrive-conflict-laptop-20260814T060945Z");
  assert.ok(c);
  assert.equal(c.original, "notes/plan.md");
  assert.equal(c.device, "laptop");
  assert.equal(c.when.toISOString(), "2026-08-14T06:09:45.000Z");
});

test("a device name with dashes still splits on the anchored timestamp", () => {
  const c = parseConflict("plan.md.bdrive-conflict-mira-laptop-20260814T060945Z");
  assert.ok(c);
  assert.equal(c.device, "mira-laptop");
  assert.equal(c.original, "plan.md");
});

test("the match is an anchored suffix, not a substring", () => {
  // a folder named after a conflict copy holds ordinary files
  assert.equal(parseConflict("a.md.bdrive-conflict-x-20260814T060945Z/b.md"), null);
  // an ending after the stamp is the new shape's: plan.md.bak's copy
  assert.equal(parseConflict("plan.md.bdrive-conflict-x-20260814T060945Z.bak")?.original, "plan.md.bak");
});

test("a malformed or truncated suffix is not a conflict copy", () => {
  for (const p of [
    "plan.md",
    "plan.md.bdrive-conflict",
    "plan.md.bdrive-conflict-laptop",
    "plan.md.bdrive-conflict-laptop-20260814",
    "plan.md.bdrive-conflict-laptop-20260814T0609Z",
    "plan.md.bdrive-conflict-laptop-2026-08-14T06:09:45Z",
    "plan.md.bdrive-conflict-way-too-long-a-device-name-to-have-survived-clip-20260814T060945Z",
  ]) {
    assert.equal(parseConflict(p), null, p);
  }
});

test("an impossible date degrades to not-a-conflict rather than a bogus Date", () => {
  assert.equal(parseConflict("plan.md.bdrive-conflict-laptop-20261314T060945Z"), null);
  assert.equal(parseConflict("plan.md.bdrive-conflict-laptop-20260230T060945Z"), null);
  assert.equal(parseConflict("plan.md.bdrive-conflict-laptop-20260814T256945Z"), null);
});

test("a conflict copy of a conflict copy resolves to the inner one", () => {
  const outer = parseConflict(
    "plan.md.bdrive-conflict-a-20260101T000000Z.bdrive-conflict-b-20260102T000000Z",
  );
  assert.ok(outer);
  assert.equal(outer.device, "b");
  assert.equal(outer.original, "plan.md.bdrive-conflict-a-20260101T000000Z");
  const inner = parseConflict(outer.original);
  assert.ok(inner);
  assert.equal(inner.original, "plan.md");
});

test("an empty device name (sanitize kept nothing) still parses", () => {
  const c = parseConflict("plan.md.bdrive-conflict--20260814T060945Z");
  assert.ok(c);
  assert.equal(c.device, "");
  assert.equal(c.original, "plan.md");
});

test("conflictName round-trips through parseConflict", () => {
  const when = new Date(Date.UTC(2026, 8, 18, 12, 11, 4));
  const name = conflictName("areas/team/notes.md", "browser", when);
  assert.equal(
    name,
    "areas/team/notes.bdrive-conflict-browser-20260918T121104Z.md",
  );
  const back = parseConflict(name);
  assert.ok(back, "the name this builds must be one the parser recognises");
  assert.equal(back.original, "areas/team/notes.md");
  assert.equal(back.device, "browser");
  assert.equal(back.when.toISOString(), when.toISOString());
});

test("conflictName sanitizes and clips the device, like the Go does", () => {
  const when = new Date(Date.UTC(2026, 0, 2, 3, 4, 5));
  const messy = conflictName("a.md", "Snow's MacBook Pro <work>", when);
  assert.match(messy, /\.bdrive-conflict-Snow-s-MacBook-Pro--work--20260102T030405Z\.md$/);
  const long = conflictName("a.md", "x".repeat(80), when);
  assert.ok(parseConflict(long), "a 32-char clip keeps the name parseable");
});

test("conflictCopyLine: 'Your edits' only for this account or this device", () => {
  const at = new Date(Date.UTC(2026, 11, 20, 1, 2, 3));
  const parked = conflictName("plan.md", "Snow Lee 🐻", at); // hub-parked under the account
  const thisMac = conflictName("plan.md", "Snow’s MacBook Pro", at); // this device's sync copy
  const other = conflictName("plan.md", "mira-laptop", at); // another device's sync copy
  const me = { account: "Snow Lee 🐻", device: "Snow’s MacBook Pro" };
  assert.match(conflictCopyLine([parked], me), /^Your edits/);
  assert.match(conflictCopyLine([thisMac], me), /^Your edits/);
  assert.equal(
    conflictCopyLine([other], me),
    "Edits from mira-laptop were saved as a copy because this file changed at the same time.",
  );
  // Signed out of everything: never "Your".
  assert.match(conflictCopyLine([parked], {}), /^Edits from Snow-Lee--/);
  assert.match(conflictCopyLine(["plan.md.weird"], me), /^Someone's edits/);
});

// #451: the ending stays last, and both shapes parse — the same fixture the
// Go rule (journal.ConflictName) is pinned to.
test("conflict names match the Go rule on the shared fixture", () => {
  const f = JSON.parse(
    readFileSync(new URL("../../../../journal/testdata/conflict_names.json", import.meta.url), "utf8"),
  ) as {
    build: { path: string; who: string; name: string }[];
    parse: { name: string; original: string; who?: string }[];
  };
  const at = new Date(Date.UTC(2026, 11, 20, 1, 2, 3));
  for (const c of f.build) {
    assert.equal(conflictName(c.path, c.who, at), c.name, c.path);
    assert.equal(parseConflict(c.name)?.original, c.path, c.name);
  }
  for (const c of f.parse) {
    const got = parseConflict(c.name);
    assert.equal(got?.original ?? "", c.original, c.name);
    if (got) assert.equal(got.device, c.who);
  }
});
