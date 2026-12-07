// Run with `npm test` (node's built-in runner; node ≥ 23 strips the types).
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

test("a shared markdown link starts summary, resolveStat with ancestors, render, heat, comments and source", () => {
  assert.deepEqual(urls(`/${ID}/notes/a%20b.md`), [
    ...shell,
    `${base}resolve?stat=1&path=notes%2Fa+b.md&ancestors=1&sort=name`,
    `${base}render?path=notes%2Fa%20b.md`,
    `${base}heat?days=30`,
    `${base}comments?status=all&path=notes%2Fa%20b.md`,
    `${base}file?path=notes%2Fa%20b.md`,
  ]);
});

test("the keys are the ones the hooks read", () => {
  const since = Date.UTC(2026, 11, 1, 0, 0, 0);
  const keys = reqs(`/${ID}/a.md`, { sort: "recent", since, pins: ["b.md"] }).map((r) => r.queryKey);
  assert.deepEqual(keys, [
    ["projects"],
    ["orgs"],
    ["summary", base, new Date(since).toISOString(), "b.md"],
    ["resolveStat", base, "a.md", "recent", true],
    ["render", base, "a.md", ""],
    ["heat", base],
    ["comments", base, "file", "a.md"],
    ["text", `${base}file?path=a.md`],
  ]);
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
    assert.deepEqual(got.map((r) => r.url), [
      ...shell,
      `${base}resolve?stat=1&path=${q}&ancestors=1&sort=name`,
      `${base}file?path=${q}`,
      `${base}heat?days=30`,
    ], p);
    assert.equal(got[4].kind, "blob", p);
    assert.deepEqual(got[4].queryKey, ["text", `${base}file?path=${q}`], p);
  }
});

test("editing a markdown file starts resolveStat, source, render and comments", () => {
  assert.deepEqual(urls(`/${ID}/edit/a.md`), [
    ...shell,
    `${base}resolve?stat=1&path=a.md&ancestors=1&sort=name`,
    `${base}file?path=a.md`,
    `${base}render?path=a.md`,
    `${base}comments?status=all&path=a.md`,
    `${base}heat?days=30`,
  ]);
});

test("editing a code file starts resolveStat and its source", () => {
  assert.deepEqual(urls(`/${ID}/edit/data.json`), [
    ...shell,
    `${base}resolve?stat=1&path=data.json&ancestors=1&sort=name`,
    `${base}file?path=data.json`,
    `${base}heat?days=30`,
  ]);
});

test("project home starts summary, root dir, heat, and home insights", () => {
  assert.deepEqual(urls(`/${ID}`), [
    ...shell,
    `${base}dir?limit=100&sort=name`,
    `${base}heat?days=30`,
    `${base}insights?mode=home`,
  ]);
});

test("insights view starts summary, root dir, insights, and heatDevices", () => {
  assert.deepEqual(urls(`/${ID}/insights/notes`, { drill: "notes/sub" }), [
    ...shell,
    `${base}dir?limit=100&sort=name`,
    `${base}resolve?stat=1&path=notes&ancestors=1&sort=name`,
    `${base}insights?scope=notes&days=30&drill=notes%2Fsub`,
    `${base}heat?by=device&days=30`,
  ]);
});

test("HTML, images, PDFs, folders, pinned versions and history start resolveStat without raw blob prefetch", () => {
  for (const [u, extra] of [
    [`/${ID}/report.html`, [`${base}resolve?stat=1&path=report.html&ancestors=1&sort=name`, `${base}heat?days=30`]],
    [`/${ID}/a.png`, [`${base}resolve?stat=1&path=a.png&ancestors=1&sort=name`, `${base}heat?days=30`]],
    [`/${ID}/a.pdf`, [`${base}resolve?stat=1&path=a.pdf&ancestors=1&sort=name`, `${base}heat?days=30`]],
    [`/${ID}/notes`, [`${base}resolve?stat=1&path=notes&ancestors=1&sort=name`, `${base}heat?days=30`]],
    [`/${ID}/a.md?v=${"a".repeat(64)}`, [`${base}resolve?stat=1&path=a.md&ancestors=1&sort=name`, `${base}render?path=a.md&sha=${"a".repeat(64)}`, `${base}heat?days=30`]],
    [`/${ID}/history/a.md`, [`${base}dir?limit=100&sort=name`, `${base}resolve?stat=1&path=a.md&ancestors=1&sort=name`, `${base}heat?days=30`]],
  ] as const) {
    assert.deepEqual(urls(u), [...shell, ...extra], u);
  }
});

test("a URL that does not name a project starts nothing", () => {
  for (const u of ["/", "/notes/a.md", "/join/abc", "/billing"]) {
    assert.deepEqual(urls(u), [], u);
  }
});

test("summary includes combined recents and pins sorted canonically", () => {
  const got = reqs(`/${ID}`, { pins: ["z.md"], recents: ["a.md", "z.md"] });
  assert.deepEqual(got[2], {
    queryKey: ["summary", base, "", "a.md\0z.md"],
    url: `${base}summary?path=a.md&path=z.md`,
  });
});

test("summary preserves commas and leading/trailing whitespace via repeated path params", () => {
  const got = reqs(`/${ID}`, { pins: [" notes, v2.md "], recents: ["a,b.md"] });
  assert.deepEqual(got[2], {
    queryKey: ["summary", base, "", " notes, v2.md \0a,b.md"],
    url: `${base}summary?path=+notes%2C+v2.md+&path=a%2Cb.md`,
  });
});

test("summary splits >50 combined recents and pins into full batches without dropping pins", () => {
  const recents = Array.from({ length: 12 }, (_, i) => `r-${String(i).padStart(2, "0")}.md`);
  const pins = Array.from({ length: 55 }, (_, i) => `p-${String(i).padStart(2, "0")}.md`);
  const since = Date.parse("2026-12-01T00:00:00Z");
  const got = reqs(`/${ID}`, { since, recents, pins });
  const summaries = got.filter((r) => r.queryKey[0] === "summary");
  assert.equal(summaries.length, 2);
  assert.match(summaries[0].url, /\?since=2026-12-01T00%3A00%3A00\.000Z&/);
  assert.doesNotMatch(summaries[1].url, /since=/);
  const u0 = new URL(summaries[0].url, "http://local").searchParams.getAll("path");
  const u1 = new URL(summaries[1].url, "http://local").searchParams.getAll("path");
  assert.equal(u0.length, 50);
  assert.equal(u1.length, 17);
  const covered = new Set([...u0, ...u1]);
  for (const p of pins) assert.equal(covered.has(p), true, `missing pin ${p}`);
  for (const r of recents) assert.equal(covered.has(r), true, `missing recent ${r}`);
});
