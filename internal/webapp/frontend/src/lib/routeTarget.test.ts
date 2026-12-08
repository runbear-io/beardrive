import { test } from "node:test";
import assert from "node:assert/strict";
import { expandPathsForTarget, lookupCachedDirEntry, resolveRouteTarget } from "./routeTarget.ts";
import { systemKey } from "./treeview.ts";

test("moved path with ?v= resolves as pinned-version without redirect (INV-06)", () => {
  const state = resolveRouteTarget({
    route: { path: "old/a.md", version: "a".repeat(64) },
    stat: { kind: "moved", moved_to: "new/a.md", moved_kind: "file" },
  });
  assert.equal(state.content.kind, "pinned-version");
  if (state.content.kind === "pinned-version") {
    assert.equal(state.content.isLiveFile, false);
    assert.equal(state.content.canShare, false);
    assert.equal(state.content.recreates, true);
  }
});

test("missing path never populates tree keep or expanded state (INV-07)", () => {
  const state = resolveRouteTarget({
    route: { path: "ghost/deep/nope.md" },
    stat: { kind: "missing" },
  });
  assert.equal(state.content.kind, "missing");
  assert.equal(state.tree.keep, "");
  assert.deepEqual(state.tree.expandPaths, []);
});

test("deleted file ?v= sets isLiveFile=false and hides Share; loading dir ?v= suppresses toolbar (INV-12)", () => {
  const deletedVer = resolveRouteTarget({
    route: { path: "gone.md", version: "b".repeat(64) },
    stat: { kind: "missing" },
  });
  assert.equal(deletedVer.content.kind, "pinned-version");
  if (deletedVer.content.kind === "pinned-version") {
    assert.equal(deletedVer.content.isLiveFile, false);
    assert.equal(deletedVer.content.canShare, false);
    assert.equal(deletedVer.content.recreates, true);
  }

  const loadingVer = resolveRouteTarget({
    route: { path: "some-folder", version: "c".repeat(64) },
    stat: undefined,
  });
  assert.equal(loadingVer.content.kind, "loading");
  assert.equal(loadingVer.content.canShare, false);
  assert.equal(loadingVer.content.isLiveFile, false);

  const liveDir = resolveRouteTarget({
    route: { path: "some-folder", version: "c".repeat(64) },
    stat: { kind: "dir", entry: { name: "some-folder", path: "some-folder", item_count: 3 } },
  });
  assert.equal(liveDir.content.kind, "dir");
  assert.equal(liveDir.content.isFileSurface, false);
});

test("scoped dashboard/history targets propagate tree.keepIsDir and targetKind for HistoryView gate (INV-19, INV-27)", () => {
  const pending = resolveRouteTarget({
    route: { path: "", view: "history", viewTarget: "accounts" },
    stat: undefined,
  });
  assert.equal(pending.tree.targetKind, "pending");

  const resolvedDir = resolveRouteTarget({
    route: { path: "", view: "history", viewTarget: "accounts" },
    stat: { kind: "dir", entry: { name: "accounts", path: "accounts", item_count: 119 } },
  });
  assert.equal(resolvedDir.tree.targetKind, "dir");
  assert.equal(resolvedDir.tree.keep, "accounts");
  assert.equal(resolvedDir.tree.keepIsDir, true);
  assert.deepEqual(resolvedDir.tree.expandPaths, ["accounts"]);
});

test("provisional cached conflict and symlink leave originalExists and inProject undefined (INV-39)", () => {
  const cached = lookupCachedDirEntry(
    new Map([
      [
        "notes/",
        {
          prefix: "notes/",
          dir_count: 0,
          file_count: 2,
          has_system: false,
          dirs: [],
          files: [
            { name: "doc.bdrive-conflict-mac-20260101T000000Z.md", path: "notes/doc.bdrive-conflict-mac-20260101T000000Z.md" },
            { name: "sym", path: "notes/sym", link: "target.md" },
          ],
          has_more: false,
        },
      ],
    ]),
    "notes/sym",
  );
  const sym = resolveRouteTarget({ route: { path: "notes/sym" }, stat: undefined, cached });
  assert.equal(sym.content.kind, "file");
  if (sym.content.kind === "file") {
    assert.equal(sym.content.provisional, true);
    assert.equal(sym.content.originalExists, undefined);
    assert.equal(sym.content.symlink?.inProject, undefined);
  }
});

test("expandPathsForTarget reveals nested system folders and files (INV-03)", () => {
  assert.deepEqual(expandPathsForTarget(".bdriveignore", false), [systemKey("")]);
  assert.deepEqual(expandPathsForTarget(".github/workflows/ci.yml", false), [
    systemKey(""),
    ".github",
    ".github/workflows",
  ]);
});
