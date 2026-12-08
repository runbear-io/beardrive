// Run with `npm test` (node's built-in runner; node >= 23 strips the types).
import { test } from "node:test";
import assert from "node:assert/strict";
import { bootRequests } from "./bootRequests.ts";
import { parseRoute } from "../router.ts";
import { MD_EXT } from "../util.ts";

const ID = "097b15df-d152-49bd-ba58-294332d11e9e";
const base = `/api/p/${ID}/`;
const reqs = (u: string, opts = {}) => bootRequests(parseRoute(u, "hub"), (p) => MD_EXT.test(p), opts);
const urls = (u: string, opts = {}) => reqs(u, opts).map((r) => r.url);
const shell = ["/api/projects", "/api/orgs", `${base}summary`];

test("never emits /tree in any boot request", () => {
  for (const u of [
    `/${ID}`,
    `/${ID}/notes`,
    `/${ID}/index.md`,
    `/${ID}/edit/index.md`,
    `/${ID}/insights`,
    `/${ID}/activity`,
    `/${ID}/a.md?v=${"a".repeat(64)}`,
  ]) {
    for (const r of reqs(u)) {
      assert.equal(r.url.includes("/tree"), false, `${u} emitted ${r.url}`);
    }
  }
});

test("a shared markdown link starts summary, resolveStat with ancestors & nested_limit=5, render, heat, comments and source", () => {
  assert.deepEqual(urls(`/${ID}/notes/a%20b.md`), [
    ...shell,
    `${base}resolve?stat=1&path=notes%2Fa+b.md&ancestors=1&sort=name&nested_limit=5`,
    `${base}render?path=notes%2Fa%20b.md`,
    `${base}heat?days=30`,
    `${base}comments?status=all&path=notes%2Fa%20b.md`,
    `${base}file?path=notes%2Fa%20b.md`,
  ]);
});

test("summary query key is independent of pins/recents; pathLiveness uses paths_only=1", () => {
  const since = Date.UTC(2026, 11, 1, 0, 0, 0);
  const keys = reqs(`/${ID}/a.md`, { sort: "recent", since, pins: ["b.md"] }).map((r) => r.queryKey);
  assert.deepEqual(keys, [
    ["projects"],
    ["orgs"],
    ["summary", base, new Date(since).toISOString()],
    ["pathLiveness", base, "b.md"],
    ["resolveStat", base, "a.md", "recent", true],
    ["render", base, "a.md", ""],
    ["heat", base],
    ["comments", base, "file", "a.md"],
    ["text", `${base}file?path=a.md`],
  ]);
});

test("/activity boot aligns summary since with now so markAllSeen avoids a 2nd /summary fetch", () => {
  const since = Date.UTC(2026, 11, 1, 0, 0, 0);
  const now = Date.UTC(2026, 11, 8, 12, 0, 0);
  const got = reqs(`/${ID}/activity`, { since, now });
  const sum = got.find((r) => r.queryKey[0] === "summary");
  assert.deepEqual(sum?.queryKey, ["summary", base, new Date(now).toISOString()]);
});

test("only the file's bytes are read as a blob; everything else is JSON", () => {
  for (const r of reqs(`/${ID}/a.md`)) {
    assert.equal(r.kind ?? "json", r.queryKey[0] === "text" ? "blob" : "json", r.url);
  }
});

test("a text, code or CSV read starts its bytes before React mounts", () => {
  for (const p of ["data.json", "src/main.ts", "rows.csv", "notes.txt"]) {
    const q = encodeURIComponent(p);
    const got = reqs(`/${ID}/${p}`);
    assert.deepEqual(
      got.map((r) => r.url),
      [
        ...shell,
        `${base}resolve?stat=1&path=${q}&ancestors=1&sort=name&nested_limit=5`,
        `${base}file?path=${q}`,
        `${base}heat?days=30`,
      ],
      p,
    );
    assert.equal(got[4].kind, "blob", p);
    assert.deepEqual(got[4].queryKey, ["text", `${base}file?path=${q}`], p);
  }
});

test("project home starts summary, infinite root dir with limit=500, heat, and home insights", () => {
  const got = reqs(`/${ID}`);
  assert.deepEqual(
    got.map((r) => r.url),
    [
      ...shell,
      `${base}dir?limit=500&sort=name`,
      `${base}heat?days=30`,
      `${base}insights?mode=home`,
    ],
  );
  assert.equal(got[3].infinite, true);
  assert.deepEqual(got[3].queryKey, ["dir", base, "", "name", "exclude", true, "full"]);
});

test("insights view splits base insights from drill insights", () => {
  assert.deepEqual(urls(`/${ID}/insights/notes`, { drill: "notes/sub" }), [
    ...shell,
    `${base}dir?limit=500&sort=name`,
    `${base}resolve?stat=1&path=notes&ancestors=1&sort=name&nested_limit=5`,
    `${base}insights?scope=notes&days=30`,
    `${base}insights?scope=notes&days=30&drill=notes%2Fsub`,
    `${base}heat?by=device&days=30`,
  ]);
  const withoutDrill = urls(`/${ID}/insights/notes`);
  assert.equal(withoutDrill.filter((u) => u.includes("/insights?")).length, 1);
});

test("a URL that does not name a project starts nothing", () => {
  for (const u of ["/", "/notes/a.md", "/join/abc", "/billing"]) {
    assert.deepEqual(urls(u), [], u);
  }
});

test("pathLiveness batches >50 combined recents and pins via ?paths_only=1 without dropping pins", () => {
  const recents = Array.from({ length: 12 }, (_, i) => `r-${String(i).padStart(2, "0")}.md`);
  const pins = Array.from({ length: 55 }, (_, i) => `p-${String(i).padStart(2, "0")}.md`);
  const since = Date.parse("2026-12-01T00:00:00Z");
  const got = reqs(`/${ID}`, { since, recents, pins });
  const summaries = got.filter((r) => r.queryKey[0] === "summary");
  const liveness = got.filter((r) => r.queryKey[0] === "pathLiveness");
  assert.equal(summaries.length, 1);
  assert.match(summaries[0].url, /since=2026-12-01T00%3A00%3A00\.000Z$/);
  assert.equal(liveness.length, 2);
  for (const l of liveness) {
    assert.equal(new URL(l.url, "http://local").searchParams.get("paths_only"), "1");
  }
  const u0 = new URL(liveness[0].url, "http://local").searchParams.getAll("path");
  const u1 = new URL(liveness[1].url, "http://local").searchParams.getAll("path");
  assert.equal(u0.length, 50);
  assert.equal(u1.length, 17);
  const covered = new Set([...u0, ...u1]);
  for (const p of pins) assert.equal(covered.has(p), true, `missing pin ${p}`);
  for (const r of recents) assert.equal(covered.has(r), true, `missing recent ${r}`);
});
