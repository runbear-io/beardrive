import { test } from "node:test";
import assert from "node:assert/strict";
import { buildDirRequest } from "../api/bootRequests.ts";
import type { DirPage } from "../api/types.ts";
import {
  cancelDirLoads,
  hasActiveDirLoads,
  loadMoreDirPageWith,
  type DirQueryCache,
  type DirQueryState,
} from "./dirLoad.ts";

class FakeQueryCache implements DirQueryCache {
  private data = new Map<string, DirPage>();
  private state = new Map<string, DirQueryState>();
  private seq = 100;

  private k(key: readonly unknown[]): string {
    return JSON.stringify(key);
  }

  seed(key: readonly unknown[], page: DirPage, overrides: Partial<DirQueryState> = {}) {
    const ks = this.k(key);
    this.data.set(ks, page);
    this.state.set(ks, {
      dataUpdatedAt: overrides.dataUpdatedAt ?? ++this.seq,
      isInvalidated: overrides.isInvalidated ?? false,
    });
  }

  invalidate(key: readonly unknown[]) {
    const ks = this.k(key);
    const cur = this.state.get(ks);
    if (cur) this.state.set(ks, { ...cur, isInvalidated: true });
  }

  getQueryData<T = DirPage>(queryKey: readonly unknown[]): T | undefined {
    return this.data.get(this.k(queryKey)) as T | undefined;
  }

  getQueryState(queryKey: readonly unknown[]): DirQueryState | undefined {
    return this.state.get(this.k(queryKey));
  }

  setQueryData<T = DirPage>(
    queryKey: readonly unknown[],
    updater: (old: T | undefined) => T | undefined,
  ): T | undefined {
    const ks = this.k(queryKey);
    const prev = this.data.get(ks) as T | undefined;
    const next = updater(prev);
    if (next === prev) return prev;
    if (next !== undefined) {
      this.data.set(ks, next as unknown as DirPage);
      this.state.set(ks, { dataUpdatedAt: ++this.seq, isInvalidated: false });
    }
    return next;
  }
}

const API = "/api/p/p-123/";

const makePage = (files: string[], hasMore: boolean, nextCursor?: string): DirPage => ({
  prefix: "notes/",
  dir_count: 0,
  file_count: files.length,
  has_system: false,
  dirs: [],
  files: files.map((p) => ({ name: p.split("/").pop()!, path: p })),
  has_more: hasMore,
  next_cursor: nextCursor,
});

test("loadMoreDirPageWith merges next page cleanly when cache is undisturbed", async () => {
  const qc = new FakeQueryCache();
  const key = buildDirRequest(API, "notes/", "name", false).queryKey;
  qc.seed(key, makePage(["notes/a.md"], true, "c1"));

  const more = await loadMoreDirPageWith(qc, API, "notes/", "name", false, async () =>
    makePage(["notes/b.md"], false),
  );
  assert.equal(more, false);
  assert.equal(hasActiveDirLoads(qc, API), false);
  assert.deepEqual(
    qc.getQueryData(key)?.files.map((f) => f.path),
    ["notes/a.md", "notes/b.md"],
  );
});

test("loadMoreDirPageWith aborts and discards stale page when cancelDirLoads fires on delete", async () => {
  const qc = new FakeQueryCache();
  const key = buildDirRequest(API, "notes/", "name", false).queryKey;
  qc.seed(key, makePage(["notes/a.md"], true, "c1"));

  let aborted = false;
  let releaseFetch!: (p: DirPage) => void;
  const fetchPromise = new Promise<DirPage>((resolve) => {
    releaseFetch = resolve;
  });

  const pending = loadMoreDirPageWith(qc, API, "notes/", "name", false, (_url, signal) => {
    signal?.addEventListener("abort", () => {
      aborted = true;
    });
    return fetchPromise as Promise<never>;
  });

  assert.equal(hasActiveDirLoads(qc, API), true);
  // Concurrent SSE delete clears deleted file from cache and cancels in-flight dir loads.
  qc.seed(key, makePage(["notes/a.md"], false));
  cancelDirLoads(qc, API);
  assert.equal(aborted, true);
  assert.equal(hasActiveDirLoads(qc, API), false);

  // Even if underlying fetch resolves with stale pre-delete page 2, it must not re-merge deleted.md.
  releaseFetch(makePage(["notes/deleted.md"], false));
  const res = await pending;
  assert.equal(res, false);
  assert.deepEqual(
    qc.getQueryData(key)?.files.map((f) => f.path),
    ["notes/a.md"],
  );
});

test("loadMoreDirPageWith blocks merge on dataUpdatedAt change, invalidation, or cursor mismatch", async () => {
  const key = buildDirRequest(API, "notes/", "name", false).queryKey;

  // Case 1: dataUpdatedAt changed while fetch was in flight (without cancelDirLoads).
  const qc1 = new FakeQueryCache();
  qc1.seed(key, makePage(["notes/a.md"], true, "c1"), { dataUpdatedAt: 10 });
  const ok1 = await loadMoreDirPageWith(qc1, API, "notes/", "name", false, async () => {
    qc1.seed(key, makePage(["notes/a.md"], true, "c1"), { dataUpdatedAt: 20 });
    return makePage(["notes/deleted.md"], false);
  });
  assert.equal(ok1, false);
  assert.deepEqual(qc1.getQueryData(key)?.files.map((f) => f.path), ["notes/a.md"]);

  // Case 2: query invalidated while fetch was in flight.
  const qc2 = new FakeQueryCache();
  qc2.seed(key, makePage(["notes/a.md"], true, "c1"));
  const ok2 = await loadMoreDirPageWith(qc2, API, "notes/", "name", false, async () => {
    qc2.invalidate(key);
    return makePage(["notes/deleted.md"], false);
  });
  assert.equal(ok2, false);
  assert.deepEqual(qc2.getQueryData(key)?.files.map((f) => f.path), ["notes/a.md"]);

  // Case 3: next_cursor changed inside updater.
  const qc3 = new FakeQueryCache();
  qc3.seed(key, makePage(["notes/a.md"], true, "c1"), { dataUpdatedAt: 10 });
  const ok3 = await loadMoreDirPageWith(qc3, API, "notes/", "name", false, async () => {
    qc3.seed(key, makePage(["notes/a.md"], true, "c2"), { dataUpdatedAt: 10 });
    return makePage(["notes/deleted.md"], false);
  });
  assert.equal(ok3, false);
  assert.deepEqual(qc3.getQueryData(key)?.files.map((f) => f.path), ["notes/a.md"]);
});
