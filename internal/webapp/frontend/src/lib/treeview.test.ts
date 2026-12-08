import { test } from "node:test";
import assert from "node:assert/strict";
import type { DirListDir, DirListFile, DirPage } from "../api/types.ts";
import {
  asciiLowerCmp,
  buildDirRows,
  flattenDirPages,
  systemKey,
  treeRowKey,
} from "./treeview.ts";

const dir = (path: string, item_count: number, time = "2026-01-01T00:00:00Z"): DirListDir => ({
  name: path.slice(path.lastIndexOf("/") + 1),
  path,
  item_count,
  time,
});

const file = (path: string, extra: Partial<DirListFile> = {}): DirListFile => ({
  name: path.slice(path.lastIndexOf("/") + 1),
  path,
  time: "2026-01-01T00:00:00Z",
  ...extra,
});

const page = (prefix: string, dirs: DirListDir[], files: DirListFile[], extra: Partial<DirPage> = {}): DirPage => ({
  prefix,
  dir_count: dirs.length,
  file_count: files.length,
  has_system: false,
  dirs,
  files,
  has_more: false,
  ...extra,
});

function labels(rows: ReturnType<typeof buildDirRows>): string[] {
  return rows.map((r) =>
    r.kind === "node"
      ? r.path
      : r.kind === "system"
        ? `[system ${r.count ?? "?"}]`
        : `[more ${r.remaining}]`,
  );
}

test("buildDirRows preserves conflict badges and fresh directory counts", () => {
  const root = page("", [dir("notes", 2)], [file("log.md", { conflict_count: 2 })]);
  const summary: SummaryResult = {
    file_count: 3,
    conflicts: [],
    files: {},
    fresh_dirs: { "notes/": 3 },
  };
  const rows = buildDirRows({
    dirPages: new Map([["", root]]),
    summary,
    expanded: new Set(),
  });
  assert.deepEqual(labels(rows), ["notes", "log.md"]);
  assert.equal(rows[0].kind === "node" && rows[0].fresh, 3);
  assert.equal(rows[0].kind === "node" && rows[0].itemCount, 2);
  assert.equal(rows[1].kind === "node" && rows[1].conflicts, 2);
});

test("buildDirRows shows Load more cursor row when has_more is true", () => {
  const root = page("", [dir("a", 1)], [file("b.md")], {
    dir_count: 1,
    file_count: 5,
    has_more: true,
    next_cursor: "cur-1",
  });
  const rows = buildDirRows({
    dirPages: new Map([["", root]]),
    expanded: new Set(),
  });
  assert.deepEqual(labels(rows), ["a", "b.md", "[more 4]"]);
});

test("buildDirRows renders System files group collapsed then expanded", () => {
  const root = page("", [], [file("a.md")], { has_system: true });
  const sysRoot = page("", [], [file(".bdriveignore"), file("_lint.py"), file("a.md")], { has_system: true });

  const collapsed = buildDirRows({
    dirPages: new Map([["", root]]),
    expanded: new Set(),
  });
  assert.deepEqual(labels(collapsed), ["a.md", "[system ?]"]);

  const expanded = buildDirRows({
    dirPages: new Map([["", root]]),
    sysDirPages: new Map([["", sysRoot]]),
    expanded: new Set([systemKey("")]),
  });
  assert.deepEqual(labels(expanded), ["a.md", "[system 2]", ".bdriveignore", "_lint.py"]);
});

test("buildDirRows recent order sorts complete folders newest first", () => {
  const root = page(
    "",
    [dir("a", 2, "2026-03-01T00:00:00Z")],
    [file("b.md", { time: "2026-04-01T00:00:00Z" })],
  );
  const sub = page(
    "a/",
    [],
    [
      file("a/new.md", { time: "2026-03-01T00:00:00Z" }),
      file("a/old.md", { time: "2026-01-01T00:00:00Z" }),
    ],
  );
  const dirPages = new Map([
    ["", root],
    ["a/", sub],
  ]);
  assert.deepEqual(
    labels(buildDirRows({ dirPages, expanded: new Set(["a"]), order: "name" })),
    ["a", "a/new.md", "a/old.md", "b.md"],
  );
  assert.deepEqual(
    labels(buildDirRows({ dirPages, expanded: new Set(["a"]), order: "recent" })),
    ["b.md", "a", "a/new.md", "a/old.md"],
  );
});

test("buildDirRows pins deep-linked keep file beyond page 1", () => {
  const root = page("", [dir("notes", 200)], []);
  const notes = page("notes/", [], [file("notes/a.md")], { file_count: 200, has_more: true });
  const rows = buildDirRows({
    dirPages: new Map([
      ["", root],
      ["notes/", notes],
    ]),
    expanded: new Set(["notes"]),
    keep: "notes/zzz.md",
    keepEntry: file("notes/zzz.md"),
  });
  assert.deepEqual(labels(rows), ["notes", "notes/a.md", "notes/zzz.md", "[more 198]"]);
});

test("flattenDirPages deduplicates multi-page InfiniteData and keeps total + last cursor", () => {
  const p1 = page("", [dir("a", 1)], [file("b.md")], { file_count: 2, system_count: 3, has_more: true, next_cursor: "c1" });
  const p2 = page("", [], [file("b.md"), file("c.md")], { file_count: 2, has_more: false });
  const merged = flattenDirPages([p1, p2])!;
  assert.deepEqual(merged.files.map((f) => f.path), ["b.md", "c.md"]);
  assert.equal(merged.system_count, 3);
  assert.equal(merged.has_more, false);
  assert.equal(merged.next_cursor, undefined);
});

test("asciiLowerCmp sorts '_', case-insensitive ASCII, and 'foo' < 'foo-bar' identically to Go", () => {
  const names = ["b.md", "_lint.py", "A.md", "foo-bar", "foo"];
  names.sort(asciiLowerCmp);
  assert.deepEqual(names, ["_lint.py", "A.md", "b.md", "foo", "foo-bar"]);
});

test("buildDirRows re-sorts preview recent-5 folder in asciiLowerCmp when order is name", () => {
  const root = page("", [dir("runs", 20)], []);
  const preview = page("runs/", [], [file("runs/z.md"), file("runs/A.md"), file("runs/_meta.md")], {
    file_count: 20,
    has_more: true,
    next_cursor: "c5",
  });
  const rows = buildDirRows({
    dirPages: new Map([
      ["", root],
      ["runs/", preview],
    ]),
    previewPrefixes: new Set(["runs/"]),
    expanded: new Set(["runs"]),
    order: "name",
  });
  assert.deepEqual(labels(rows), ["runs", "runs/_meta.md", "runs/A.md", "runs/z.md", "[more 17]"]);
});

test("buildDirRows hides Show more when keep injection brings shown count up to server total", () => {
  const root = page("", [dir("notes", 2)], []);
  const sub = page("notes/", [], [file("notes/a.md")], { file_count: 2, has_more: true, next_cursor: "c1" });
  const rows = buildDirRows({
    dirPages: new Map([
      ["", root],
      ["notes/", sub],
    ]),
    expanded: new Set(["notes"]),
    keep: "notes/b.md",
    keepEntry: file("notes/b.md"),
  });
  assert.deepEqual(labels(rows), ["notes", "notes/a.md", "notes/b.md"]);
});

test("buildDirRows enriches synthetic ancestors via ancestorEntries for recent ordering", () => {
  const root = page("", [dir("notes", 1, "2026-01-01T00:00:00Z")], [], {
    dir_count: 2,
    has_more: true,
    next_cursor: "c1",
  });
  const rows = buildDirRows({
    dirPages: new Map([["", root]]),
    ancestorEntries: new Map([["alpha", dir("alpha", 7, "2026-05-01T00:00:00Z")]]),
    expanded: new Set(["alpha"]),
    order: "recent",
    keep: "alpha/new.md",
    keepEntry: file("alpha/new.md", { time: "2026-05-01T00:00:00Z" }),
  });
  assert.equal(rows[0].kind, "node");
  if (rows[0].kind === "node") {
    assert.equal(rows[0].path, "alpha");
    assert.equal(rows[0].itemCount, 7);
  }
});

test("buildDirRows displays collapsed system_count and expands deep-linked system keep paths", () => {
  const root = page("", [], [file("readme.md")], { system_count: 4, has_system: true });
  const collapsed = buildDirRows({ dirPages: new Map([["", root]]), expanded: new Set() });
  const sysRow = collapsed.find((r) => r.kind === "system");
  assert.equal(sysRow?.kind, "system");
  if (sysRow?.kind === "system") assert.equal(sysRow.count, 4);

  const sysPage = page("", [dir(".github", 1)], [], { dir_count: 1, file_count: 0, system_count: 1, has_system: true });
  const ghPage = page(".github/", [], [file(".github/ci.yml")]);
  const open = buildDirRows({
    dirPages: new Map([
      ["", root],
      [".github/", ghPage],
    ]),
    sysDirPages: new Map([["", sysPage]]),
    expanded: new Set([systemKey(""), ".github"]),
    keep: ".github/ci.yml",
    keepEntry: file(".github/ci.yml"),
  });
  assert.deepEqual(labels(open), ["readme.md", "[system 1]", ".github", ".github/ci.yml"]);

  // Deleting the last direct system file removes System files even if sysDirPages still holds an empty expanded entry.
  const emptied = page("", [], [file("readme.md")], { system_count: 0, has_system: false });
  const emptiedSys = page("", [], [], { dir_count: 0, file_count: 0, system_count: 0, has_system: false });
  const afterDelete = buildDirRows({
    dirPages: new Map([["", emptied]]),
    sysDirPages: new Map([["", emptiedSys]]),
    expanded: new Set([systemKey("")]),
  });
  assert.deepEqual(labels(afterDelete), ["readme.md"]);
});

test("buildDirRows emits includeSystem more row when sysDirPage has_more", () => {
  const root = {
    prefix: "",
    dir_count: 0,
    file_count: 1,
    has_system: true,
    dirs: [],
    files: [file("readme.md")],
    has_more: false,
  };
  const sysRoot = {
    prefix: "",
    dir_count: 1,
    file_count: 2,
    system_count: 3,
    has_system: true,
    dirs: [dir(".obsidian", 1)],
    files: [file(".gitignore"), file("readme.md")],
    has_more: true,
    next_cursor: "c2",
  };
  const rows = buildDirRows({
    dirPages: new Map([["", root]]),
    sysDirPages: new Map([["", sysRoot]]),
    expanded: new Set(["\u0000sys:"]),
  });
  assert.deepEqual(rows.map((r) => (r.kind === "more" ? { kind: r.kind, sys: !!r.includeSystem, depth: r.depth, rem: r.remaining } : r.kind)), [
    "node",
    "system",
    "node",
    "node",
    { kind: "more", sys: true, depth: 1, rem: 1 },
  ]);
  const keys = rows.map(treeRowKey);
  assert.equal(new Set(keys).size, keys.length);

  // When both normal dirPage and expanded sysDirPage have has_more, their "more" keys stay distinct.
  const pagedBoth = buildDirRows({
    dirPages: new Map([["", { ...root, file_count: 2, has_more: true, next_cursor: "c1" }]]),
    sysDirPages: new Map([["", sysRoot]]),
    expanded: new Set(["\u0000sys:"]),
  });
  const bothKeys = pagedBoth.map(treeRowKey);
  assert.equal(new Set(bothKeys).size, bothKeys.length);
  assert.equal(bothKeys.includes("more:"), true);
  assert.equal(bothKeys.includes("more-sys:"), true);
});

test("buildDirRows interleaves dirs and files in recent order even while has_more is true", () => {
  const pagedRecent = page(
    "",
    [
      dir("old-dir", 5, "2026-01-01T00:00:00Z"),
      dir("tie", 2, "2026-03-01T00:00:00Z"),
    ],
    [
      file("newest.md", { time: "2026-04-01T00:00:00Z" }),
      file("tie.md", { time: "2026-03-01T00:00:00Z" }),
    ],
    { dir_count: 4, file_count: 3, has_more: true, next_cursor: "c1" },
  );
  assert.deepEqual(
    labels(buildDirRows({ dirPages: new Map([["", pagedRecent]]), expanded: new Set(), order: "recent" })),
    ["newest.md", "tie", "tie.md", "old-dir", "[more 3]"],
  );
});
