// Run with `npm test` (node's built-in runner; node ≥ 23 strips the types).
// Node has no localStorage, which is what makes the hostile-browser branches
// cheap to pin: the bare run IS the "storage missing" case.
import { test } from "node:test";
import assert from "node:assert/strict";
import {
  absTime,
  displayName,
  headingSlug,
  lastProject,
  rememberProject,
  resolveWikilinkPath,
  splitWikiTarget,
} from "./util.ts";

// Swap globalThis.localStorage for the length of one call, always putting the
// original back — later tests in the same process must not inherit a stub.
function withStorage(stub: unknown, fn: () => void) {
  const g = globalThis as { localStorage?: unknown };
  const had = "localStorage" in g;
  const prev = g.localStorage;
  g.localStorage = stub;
  try {
    fn();
  } finally {
    if (had) g.localStorage = prev;
    else delete g.localStorage;
  }
}

test("no storage at all: reads empty, writes stay silent", () => {
  assert.equal(lastProject(), "");
  assert.doesNotThrow(() => rememberProject("p1"));
});

test("round-trips the last project through storage", () => {
  const m = new Map<string, string>();
  withStorage(
    {
      getItem: (k: string) => m.get(k) ?? null,
      setItem: (k: string, v: string) => void m.set(k, v),
    },
    () => {
      assert.equal(lastProject(), "");
      rememberProject("p1");
      assert.equal(lastProject(), "p1");
      rememberProject("p2");
      assert.equal(lastProject(), "p2");
    },
  );
});

test("a #heading or ^block suffix names the fragment, not the file", () => {
  assert.deepEqual(splitWikiTarget("other-doc#Target Heading"), { file: "other-doc", fragment: "#target-heading" });
  assert.deepEqual(splitWikiTarget("doc#^abc123"), { file: "doc", fragment: "#abc123" });
  assert.deepEqual(splitWikiTarget("doc^abc123"), { file: "doc", fragment: "#abc123" });
  assert.deepEqual(splitWikiTarget("#Only Here"), { file: "", fragment: "#only-here" });
  assert.deepEqual(splitWikiTarget("doc#"), { file: "doc", fragment: "" });
});

test("resolveWikilinkPath reads only own string entries", () => {
  const map = { guide: "docs/guide.md" } as unknown as Record<string, string>;
  assert.equal(resolveWikilinkPath(map, "guide"), "docs/guide.md");
  assert.equal(resolveWikilinkPath(map, "constructor"), undefined);
  assert.equal(resolveWikilinkPath(map, "toString"), undefined);
  assert.equal(resolveWikilinkPath(map, "__proto__"), undefined);
  assert.equal(resolveWikilinkPath(map, "missing"), undefined);
  assert.equal(resolveWikilinkPath(undefined, "guide"), undefined);
});

test("heading slugs match the hub's ids, Unicode kept", () => {
  assert.equal(headingSlug("Target Heading"), "target-heading");
  assert.equal(headingSlug("  Hello, World!  "), "hello-world");
  assert.equal(headingSlug("snake_case-name"), "snake-case-name");
  assert.equal(headingSlug("한글 제목"), "한글-제목");
  // NFD input slugs to the NFC id the server emits.
  assert.equal(headingSlug("한글".normalize("NFD")), "한글");
  assert.equal(headingSlug("Ünïcode"), "ünïcode");
  assert.equal(headingSlug("!!!"), "heading");
});

test("storage that throws is swallowed on both sides", () => {
  const boom = () => {
    throw new Error("SecurityError");
  };
  withStorage({ getItem: boom, setItem: boom }, () => {
    assert.equal(lastProject(), "");
    assert.doesNotThrow(() => rememberProject("p1"));
  });
});

test("displayName prefers the display name, then the email's local part", () => {
  assert.equal(displayName({ user: "snow@x.io", user_name: "Snow Lee" }), "Snow Lee");
  assert.equal(displayName({ user: "snow@x.io" }), "snow");
  assert.equal(displayName({ author: "laptop" }), "laptop");
  assert.equal(displayName({}), "unknown");
});

test("absTime renders date · time in the given locale", () => {
  const d = new Date(2026, 8, 30, 8, 53);
  assert.equal(absTime(d, "en-US").replace(/ /g, " "), "Sep 30, 2026 · 8:53 AM");
  assert.equal(absTime("not a date"), "");
});
