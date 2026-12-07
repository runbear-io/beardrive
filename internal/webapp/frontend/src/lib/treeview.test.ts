import { test } from "node:test";
import assert from "node:assert/strict";
import type { DirListDir, DirListFile, DirPage, SummaryResult } from "../api/types.ts";
import {
  applyDirPageDeltas,
  applyDirPageDeltasChecked,
  applySummaryDeltasChecked,
  buildDirRows,
  mergeDirPages,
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
  assert.deepEqual(labels(rows), ["notes", "notes/a.md", "notes/zzz.md", "[more 199]"]);
});

test("mergeDirPages appends unique cursor results and updates has_more", () => {
  const p1 = page("", [dir("a", 1)], [file("b.md")], { file_count: 2, has_more: true, next_cursor: "c1" });
  const p2 = page("", [], [file("b.md"), file("c.md")], { file_count: 2, has_more: false });
  const merged = mergeDirPages(p1, p2);
  assert.deepEqual(merged.files.map((f) => f.path), ["b.md", "c.md"]);
  assert.equal(merged.has_more, false);
  assert.equal(merged.next_cursor, undefined);
});

test("applyDirPageDeltas inserts puts, deletes, system flags, and subdir timestamps", () => {
  const start = page("", [dir("notes", 1, "2026-01-01T00:00:00Z")], [file("a.md")]);
  const updated = applyDirPageDeltas(
    start,
    [
      { path: "b.md", op: "put", size: 12, time: "2026-02-01T00:00:00Z" },
      { path: ".hidden", op: "put", size: 1, time: "2026-02-01T00:00:00Z" },
      { path: "notes/sub.md", op: "put", size: 5, time: "2026-03-01T00:00:00Z" },
      { path: "a.md", op: "delete" },
    ],
    "recent",
    false,
  );
  assert.equal(updated.has_system, true);
  assert.equal(updated.file_count, 1);
  assert.deepEqual(updated.files.map((f) => f.path), ["b.md"]);
  assert.equal(updated.dirs[0].time, "2026-03-01T00:00:00Z");
});

test("applySummaryDeltas updates fresh_dirs, latest_time, conflicts, and tracked files", () => {
  const start: SummaryResult = {
    file_count: 1,
    latest_time: "2026-01-01T00:00:00Z",
    conflicts: [],
    files: { "notes/a.md": { live: true } },
    fresh_dirs: {},
  };
  const since = Date.parse("2026-02-01T00:00:00Z");
  const res = applySummaryDeltasChecked(
    start,
    [
      { path: "notes/deep/new.md", op: "put", time: "2026-02-05T00:00:00Z", size: 10 },
      { path: "notes/a.md", op: "delete" },
    ],
    since,
  );
  assert.equal(res.needsInvalidate, true);
  assert.equal(res.summary.latest_time, "2026-02-05T00:00:00Z");
  assert.equal(res.summary.fresh_dirs?.["notes/"], 1);
  assert.equal(res.summary.fresh_dirs?.["notes/deep/"], 1);
  assert.equal(res.summary.files["notes/a.md"].live, false);
});

test("applyDirPageDeltasChecked avoids double-counting on paginated directories", () => {
  const paginated = page("", [dir("notes", 2, "2026-01-01T00:00:00Z")], [file("a.md")], {
    dir_count: 5,
    file_count: 10,
    has_more: true,
    next_cursor: "c1",
  });
  // Unseen direct file, unseen subdir (even in recent sort), and conflict copy with unseen original:
  const res = applyDirPageDeltasChecked(
    paginated,
    [
      { path: "z-on-page2.md", op: "put", time: "2026-02-01T00:00:00Z" },
      { path: "other-dir/sub.md", op: "put", time: "2026-02-01T00:00:00Z" },
      { path: "z-on-page2.bdrive-conflict-mac-20260201T000000Z.md", op: "put", time: "2026-02-01T00:00:00Z" },
    ],
    "recent",
    false,
  );
  assert.equal(res.needsInvalidate, true);
  assert.equal(res.page.file_count, 10);
  assert.equal(res.page.dir_count, 5);
  assert.deepEqual(res.page.files.map((f) => f.path), ["a.md"]);
  assert.deepEqual(res.page.dirs.map((d) => d.path), ["notes"]);
});

test("applyDirPageDeltasChecked flags subdir deletes so ghost folders cannot linger", () => {
  const start = page("", [dir("notes", 1, "2026-01-01T00:00:00Z")], [file("a.md")]);
  const res = applyDirPageDeltasChecked(
    start,
    [{ path: "notes/only-file.md", op: "delete" }],
    "name",
    false,
  );
  assert.equal(res.needsInvalidate, true);
});

test("applySummaryDeltasChecked keeps root puts patch-only while revalidating folder puts and deletes", () => {
  const start: SummaryResult = {
    file_count: 5,
    latest_time: "2026-01-01T00:00:00Z",
    conflicts: [],
    files: {},
    fresh_dirs: {},
  };
  const since = Date.parse("2026-02-01T00:00:00Z");
  // Root put does not alter fresh_dirs: safe to patch without summary refetch.
  const rootPut = applySummaryDeltasChecked(
    start,
    [{ path: "peer-cost.md", op: "put", time: "2026-02-05T00:00:00Z", size: 22 }],
    since,
  );
  assert.equal(rootPut.needsInvalidate, false);
  assert.equal(rootPut.summary.latest_time, "2026-02-05T00:00:00Z");

  // Subfolder put with active since marks summary stale so repeat edits never inflate N new.
  const folderPut = applySummaryDeltasChecked(
    start,
    [{ path: "notes/a.md", op: "put", time: "2026-02-06T00:00:00Z", size: 10 }],
    since,
  );
  assert.equal(folderPut.needsInvalidate, true);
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
    file_count: 3,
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
    dirPages: new Map([["", { ...root, has_more: true, next_cursor: "c1" }]]),
    sysDirPages: new Map([["", sysRoot]]),
    expanded: new Set(["\u0000sys:"]),
  });
  const bothKeys = pagedBoth.map(treeRowKey);
  assert.equal(new Set(bothKeys).size, bothKeys.length);
  assert.equal(bothKeys.includes("more:"), true);
  assert.equal(bothKeys.includes("more-sys:"), true);
});

test("applyDirPageDeltasChecked invalidates folder when deleted original had folded conflicts", () => {
  const start = page("", [], [file("doc.md", { conflict_count: 1 }), file("other.md")]);
  const res = applyDirPageDeltasChecked(start, [{ path: "doc.md", op: "delete" }], "name", false);
  assert.equal(res.needsInvalidate, true);
  assert.deepEqual(res.page.files.map((f) => f.path), ["other.md"]);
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
