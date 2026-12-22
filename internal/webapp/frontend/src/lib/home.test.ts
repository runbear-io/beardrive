import { test } from "node:test";
import assert from "node:assert/strict";
import type { HistoryEntry } from "../api/types.ts";
import { conflictDeviceName, devicesFrom, mergeEntries, freshness, greeting, sinceSummary } from "./home.ts";

const e = (time: string, path: string, dev: string, extra: Partial<HistoryEntry> = {}): HistoryEntry => ({
  time,
  kind: "edit",
  path,
  device: { id: dev, name: dev + "-name" },
  ...extra,
});

test("greeting uses the first name and the hour", () => {
  assert.equal(greeting("Liam Hwang", new Date(2026, 0, 1, 9)), "Good morning, Liam");
  assert.equal(greeting("", new Date(2026, 0, 1, 14)), "Good afternoon");
});

test("since summary counts the server-filtered page, including same-second changes", () => {
  const list = [
    e("2026-10-16T10:00:00Z", "a.md", "d1", { session: "s", note: "claude-code session s" }),
    e("2026-10-16T09:00:00Z", "a.md", "d2"),
    e("2026-10-16T09:00:00Z", "b.md", "d2"),
  ];
  assert.deepEqual(sinceSummary(list, false), { changes: 3, files: 2, agent: 1, capped: false });
  assert.equal(sinceSummary(list, true).capped, true);
});

test("merge keeps two same-second edits of one path from one device", () => {
  const a = e("2026-10-16T09:00:00Z", "a.md", "d1", { seq: 7 });
  const b = e("2026-10-16T09:00:00Z", "a.md", "d1", { seq: 8 });
  assert.equal(mergeEntries([a, b], [a]).length, 2);
});

test("devices: newest first, agent from the newest stamped change, you marked", () => {
  const d = devicesFrom(
    [
      e("2026-10-16T10:00:00Z", "a", "d1"),
      e("2026-10-16T09:00:00Z", "a", "d2", { user: "me@x" }),
      e("2026-10-16T08:00:00Z", "a", "d1", { session: "s", note: "codex session s" }),
    ],
    "me@x",
  );
  assert.deepEqual(
    d.map((x) => [x.id, x.agent, x.you]),
    [
      ["d1", "Codex", false],
      ["d2", undefined, true],
    ],
  );
});

test("freshness thresholds", () => {
  assert.equal(freshness(null), "stale");
  assert.equal(freshness(0), "fresh");
  assert.equal(freshness(6), "fresh");
  assert.equal(freshness(20), "aging");
  assert.equal(freshness(60), "stale");
});

test("merging two pages keeps each change once, newest first", () => {
  const x = e("2026-10-16T10:00:00Z", "a", "d1");
  const y = e("2026-10-16T09:00:00Z", "b", "d1");
  assert.deepEqual(mergeEntries([x], [y, x]).map((v) => v.path), ["a", "b"]);
});

test("a conflict card names the device the way history does, not by its file-name slug", () => {
  const h = [e("2026-10-16T10:00:00Z", "a", "d1", { device: { id: "d1", name: "Cam’s MacBook Pro" } })];
  assert.equal(conflictDeviceName("Cam-s-MacBook-Pro", h), "Cam’s MacBook Pro");
  assert.equal(conflictDeviceName("Laptop", h), "Laptop");
});
