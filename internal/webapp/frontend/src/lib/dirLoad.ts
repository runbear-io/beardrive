import { buildDirRequest } from "../api/bootRequests.ts";
import type { DirPage } from "../api/types";
import { mergeDirPages, type TreeOrder } from "./treeview.ts";

export interface DirQueryState {
  dataUpdatedAt: number;
  isInvalidated: boolean;
}

export interface DirQueryCache {
  getQueryData<T = DirPage>(queryKey: readonly unknown[]): T | undefined;
  getQueryState(queryKey: readonly unknown[]): DirQueryState | undefined;
  setQueryData<T = DirPage>(
    queryKey: readonly unknown[],
    updater: (old: T | undefined) => T | undefined,
  ): unknown;
}

const epochs = new WeakMap<object, Map<string, number>>();
const controllers = new WeakMap<object, Map<string, Set<AbortController>>>();

function getEpoch(qc: object, apiBase: string): number {
  return epochs.get(qc)?.get(apiBase) ?? 0;
}

function getControllers(qc: object, apiBase: string): Set<AbortController> {
  let byBase = controllers.get(qc);
  if (!byBase) {
    byBase = new Map();
    controllers.set(qc, byBase);
  }
  let set = byBase.get(apiBase);
  if (!set) {
    set = new Set();
    byBase.set(apiBase, set);
  }
  return set;
}

// Bump epoch and abort every in-flight loadMoreDirPage request for apiBase so
// stale paginated pages never merge back after a change/scope/resync event.
export function cancelDirLoads(qc: DirQueryCache, apiBase: string): void {
  let byBase = epochs.get(qc);
  if (!byBase) {
    byBase = new Map();
    epochs.set(qc, byBase);
  }
  byBase.set(apiBase, (byBase.get(apiBase) ?? 0) + 1);
  const active = controllers.get(qc)?.get(apiBase);
  if (!active?.size) return;
  const list = [...active];
  active.clear();
  for (const ac of list) ac.abort();
}

export function hasActiveDirLoads(qc: DirQueryCache, apiBase: string): boolean {
  return (controllers.get(qc)?.get(apiBase)?.size ?? 0) > 0;
}

export async function loadMoreDirPageWith(
  qc: DirQueryCache,
  apiBase: string,
  prefix: string,
  sort: TreeOrder,
  includeSystem: boolean,
  fetchJSON: <T>(url: string, signal?: AbortSignal) => Promise<T>,
): Promise<boolean> {
  const req = buildDirRequest(apiBase, prefix, sort, includeSystem);
  const key = req.queryKey;
  const current = qc.getQueryData<DirPage>(key);
  if (!current?.has_more || !current.next_cursor) return false;

  const startCursor = current.next_cursor;
  const startUpdatedAt = qc.getQueryState(key)?.dataUpdatedAt ?? 0;
  const startEpoch = getEpoch(qc, apiBase);
  const ac = new AbortController();
  const active = getControllers(qc, apiBase);
  active.add(ac);

  try {
    const next = await fetchJSON<DirPage>(
      req.url + "&cursor=" + encodeURIComponent(startCursor),
      ac.signal,
    );
    const st = qc.getQueryState(key);
    if (
      ac.signal.aborted ||
      getEpoch(qc, apiBase) !== startEpoch ||
      !st ||
      st.isInvalidated ||
      st.dataUpdatedAt !== startUpdatedAt
    ) {
      return false;
    }
    let merged = false;
    qc.setQueryData<DirPage>(key, (prev) => {
      if (!prev || prev.next_cursor !== startCursor || getEpoch(qc, apiBase) !== startEpoch) {
        return prev;
      }
      merged = true;
      return mergeDirPages(prev, next);
    });
    return merged ? next.has_more : false;
  } catch (err) {
    if (ac.signal.aborted || (err instanceof Error && err.name === "AbortError")) {
      return false;
    }
    throw err;
  } finally {
    active.delete(ac);
  }
}
