import { useMemo, useRef } from "react";
import { useQueries, useQuery, useQueryClient, type QueryClient } from "@tanstack/react-query";
import { getJSON } from "../api/http";
import {
  buildDirRequest,
  buildInsightsRequest,
  buildResolveStatRequest,
  buildSummaryBatchRequests,
  buildSummaryRequest,
} from "../api/bootRequests";
import type {
  ChangeFileDelta,
  DirPage,
  HeatMap,
  HistoryEntry,
  InsightsResponse,
  ResolveStatResult,
  SummaryResult,
} from "../api/types";
import {
  applyDirPageDeltas,
  applyDirPageDeltasChecked,
  applySummaryDeltas,
  applySummaryDeltasChecked,
  type TreeOrder,
} from "../lib/treeview";
import { cancelDirLoads, hasActiveDirLoads, loadMoreDirPageWith } from "../lib/dirLoad";

export function dirQueryKey(
  apiBase: string,
  prefix: string,
  sort: TreeOrder,
  includeSystem = false,
) {
  return buildDirRequest(apiBase, prefix, sort, includeSystem).queryKey;
}

export function summaryQueryKey(
  apiBase: string,
  sinceMs = 0,
  paths: readonly string[] = [],
) {
  return buildSummaryRequest(apiBase, sinceMs, paths).queryKey;
}

export function resolveStatQueryKey(
  apiBase: string,
  path: string,
  sort: TreeOrder,
  ancestors = true,
) {
  return buildResolveStatRequest(apiBase, path, sort, ancestors).queryKey;
}

export function insightsQueryKey(
  apiBase: string,
  mode: "home" | "full",
  scope = "",
  days = 30,
  drill: string | null = null,
) {
  return buildInsightsRequest(apiBase, mode, scope, days, drill).queryKey;
}

// Single paginated directory slice from SQL (/api/p/{id}/dir).
export function useDirPage(
  apiBase: string,
  prefix: string,
  sort: TreeOrder,
  includeSystem = false,
  enabled = true,
): DirPage | undefined {
  const req = buildDirRequest(apiBase, prefix, sort, includeSystem);
  const q = useQuery({
    queryKey: req.queryKey,
    queryFn: ({ signal }) => getJSON<DirPage>(req.url, signal),
    enabled: enabled && !!apiBase,
    staleTime: 60_000,
  });
  return q.data;
}

// Parallel per-directory queries for the expanded sidebar tree and any active
// System files subgroups.
export function useDirTreeQueries(
  apiBase: string,
  prefixes: readonly string[],
  sysPrefixes: readonly string[],
  sort: TreeOrder,
  enabled = true,
) {
  const uniquePrefixes = useMemo(() => {
    const out: string[] = [];
    const seen = new Set<string>();
    for (const p of prefixes) {
      if (seen.has(p)) continue;
      seen.add(p);
      out.push(p);
    }
    return out;
  }, [prefixes]);

  const uniqueSysPrefixes = useMemo(() => {
    const out: string[] = [];
    const seen = new Set<string>();
    for (const p of sysPrefixes) {
      if (seen.has(p)) continue;
      seen.add(p);
      out.push(p);
    }
    return out;
  }, [sysPrefixes]);

  const specs = useMemo(() => {
    const list: { prefix: string; includeSystem: boolean; queryKey: unknown[]; url: string }[] = [];
    for (const p of uniquePrefixes) {
      const req = buildDirRequest(apiBase, p, sort, false);
      list.push({ prefix: p, includeSystem: false, ...req });
    }
    for (const p of uniqueSysPrefixes) {
      const req = buildDirRequest(apiBase, p, sort, true);
      list.push({ prefix: p, includeSystem: true, ...req });
    }
    return list;
  }, [apiBase, uniquePrefixes, uniqueSysPrefixes, sort]);

  const results = useQueries({
    queries: specs.map((s) => ({
      queryKey: s.queryKey,
      queryFn: ({ signal }: { signal: AbortSignal }) => getJSON<DirPage>(s.url, signal),
      enabled: enabled && !!apiBase,
      staleTime: 60_000,
    })),
  });

  const prevRef = useRef<{ apiBase: string; dir: Map<string, DirPage>; sys: Map<string, DirPage> }>({
    apiBase,
    dir: new Map(),
    sys: new Map(),
  });
  if (prevRef.current.apiBase !== apiBase) {
    prevRef.current = { apiBase, dir: new Map(), sys: new Map() };
  }

  return useMemo(() => {
    const dirPages = new Map<string, DirPage>();
    const sysDirPages = new Map<string, DirPage>();
    let loading = false;
    for (let i = 0; i < specs.length; i++) {
      const s = specs[i];
      const r = results[i];
      if (r?.isLoading) loading = true;
      if (r?.data) {
        if (s.includeSystem) sysDirPages.set(s.prefix, r.data);
        else dirPages.set(s.prefix, r.data);
      } else if (!r?.isError) {
        // Keep previous sort order's cached DirPage while the new order loads so
        // toggling name <-> recent does not briefly empty the sidebar tree.
        const prevMap = s.includeSystem ? prevRef.current.sys : prevRef.current.dir;
        const prev = prevMap.get(s.prefix);
        if (prev) {
          if (s.includeSystem) sysDirPages.set(s.prefix, prev);
          else dirPages.set(s.prefix, prev);
        }
      }
    }
    prevRef.current = { apiBase, dir: dirPages, sys: sysDirPages };
    return { dirPages, sysDirPages, loading };
  }, [apiBase, specs, results]);
}

// Fetch the next cursor page for a directory and merge it into the cached DirPage.
export async function loadMoreDirPage(
  qc: QueryClient,
  apiBase: string,
  prefix: string,
  sort: TreeOrder,
  includeSystem = false,
): Promise<boolean> {
  return loadMoreDirPageWith(qc, apiBase, prefix, sort, includeSystem, getJSON);
}

/* Lightweight project summary (/summary): total file count, latest edit time,
   active conflicts, fresh directory counts since `sinceMs`, and live status
   for all requested paths (pins / recent items, split into batches of 50).

   5-minute refetchInterval is insurance against a quietly dead SSE stream. */
export function useSummary(
  apiBase: string,
  sinceMs = 0,
  paths: readonly string[] = [],
  enabled = true,
): SummaryResult | undefined {
  const reqs = useMemo(
    () => buildSummaryBatchRequests(apiBase, sinceMs, paths),
    [apiBase, sinceMs, paths],
  );
  const results = useQueries({
    queries: reqs.map((req) => ({
      queryKey: req.queryKey,
      queryFn: ({ signal }: { signal: AbortSignal }) => getJSON<SummaryResult>(req.url, signal),
      enabled: enabled && !!apiBase,
      refetchInterval: 300_000,
    })),
  });
  return useMemo(() => {
    const first = results[0]?.data;
    if (!first) return undefined;
    if (results.length === 1) return first;
    const files: SummaryResult["files"] = { ...first.files };
    for (let i = 1; i < results.length; i++) {
      const extra = results[i]?.data?.files;
      if (extra) Object.assign(files, extra);
    }
    return { ...first, files };
  }, [results]);
}

// Resolve path status + optional sidebar ancestor DirPages in 1 round trip.
export function useResolveStat(
  apiBase: string,
  path: string,
  sort: TreeOrder,
  ancestors = true,
  enabled = true,
) {
  const qc = useQueryClient();
  const req = buildResolveStatRequest(apiBase, path, sort, ancestors);
  return useQuery({
    queryKey: req.queryKey,
    queryFn: async ({ signal }) => {
      const res = await getJSON<ResolveStatResult>(req.url, signal);
      for (const p of res.ancestors ?? []) {
        const dirKey = dirQueryKey(apiBase, p.prefix, sort, false);
        if (!qc.getQueryData(dirKey)) {
          qc.setQueryData(dirKey, p);
        }
      }
      return res;
    },
    enabled: enabled && !!apiBase && !!path,
    staleTime: 60_000,
  });
}

// Server-computed Insights metrics (/api/p/{id}/insights).
export function useInsights(
  apiBase: string,
  scope = "",
  days = 30,
  drill: string | null = null,
  enabled = true,
) {
  const req = buildInsightsRequest(apiBase, "full", scope, days, drill);
  return useQuery({
    queryKey: req.queryKey,
    queryFn: ({ signal }) => getJSON<InsightsResponse>(req.url, signal),
    enabled: enabled && !!apiBase,
    staleTime: 60_000,
  });
}

// Compact Home summary slice from /insights?mode=home (stale_hot, reads_by_folder).
export function useHomeInsights(apiBase: string, enabled = true): InsightsResponse | undefined {
  const req = buildInsightsRequest(apiBase, "home");
  const q = useQuery({
    queryKey: req.queryKey,
    queryFn: ({ signal }) => getJSON<InsightsResponse>(req.url, signal),
    enabled: enabled && !!apiBase,
    staleTime: 60_000,
  });
  return q.data;
}

/* ---- read heat ----
   30-day read counts per path from the heat API (hub only). Counts only —
   the server never says who read what. */
export function useHeat(apiBase: string, enabled: boolean) {
  const q = useQuery({
    queryKey: ["heat", apiBase],
    queryFn: () => getJSON<{ entries: HeatMap }>(apiBase + "heat?days=30"),
    enabled,
    staleTime: 60_000,
  });
  return q.data?.entries ?? null;
}

// The folder's change feed, straight from the journals (hub only).
export function useFolderHistory(apiBase: string, prefix: string, enabled: boolean) {
  const q = useQuery({
    queryKey: ["history", apiBase, "prefix", prefix, 20],
    queryFn: () =>
      getJSON<{ entries: HistoryEntry[] }>(
        apiBase + "history?prefix=" + encodeURIComponent(prefix) + "&n=20",
      ),
    enabled,
    staleTime: 15_000,
  });
  return q.data?.entries ?? null;
}

export function applyDeltasToCachedBrowse(
  qc: QueryClient,
  apiBase: string,
  deltas: ChangeFileDelta[],
): { staleDirKeys: (readonly unknown[])[]; staleSummaryKeys: (readonly unknown[])[] } {
  const staleDirKeys: (readonly unknown[])[] = [];
  const staleSummaryKeys: (readonly unknown[])[] = [];
  if (!deltas.length) return { staleDirKeys, staleSummaryKeys };
  cancelDirLoads(qc, apiBase);
  for (const entry of qc.getQueryCache().findAll({ queryKey: ["dir", apiBase] })) {
    const key = entry.queryKey;
    const old = qc.getQueryData<DirPage>(key);
    if (!old) continue;
    const sortOrder: TreeOrder = key[3] === "recent" ? "recent" : "name";
    const includeSystem = Boolean(key[4]);
    const res = applyDirPageDeltasChecked(old, deltas, sortOrder, includeSystem);
    if (res.page !== old) qc.setQueryData<DirPage>(key, res.page);
    if (res.needsInvalidate) staleDirKeys.push(key);
  }
  for (const entry of qc.getQueryCache().findAll({ queryKey: ["summary", apiBase] })) {
    const key = entry.queryKey;
    const old = qc.getQueryData<SummaryResult>(key);
    if (!old) continue;
    const sinceIso = typeof key[2] === "string" ? key[2] : "";
    const sinceMs = sinceIso ? Date.parse(sinceIso) || 0 : 0;
    const res = applySummaryDeltasChecked(old, deltas, sinceMs);
    if (res.summary !== old) qc.setQueryData<SummaryResult>(key, res.summary);
    if (res.needsInvalidate) staleSummaryKeys.push(key);
  }
  return { staleDirKeys, staleSummaryKeys };
}

/* Cancel any in-flight /dir or /summary reads that predate a mutation, apply
   optimistic deltas immediately when cached, and revalidate in the background
   with the mutation's recorded receipt so full server metadata is restored. */
export async function patchBrowseAndRevalidate(
  qc: QueryClient,
  apiBase: string,
  deltas: ChangeFileDelta[] = [],
): Promise<void> {
  cancelDirLoads(qc, apiBase);
  await Promise.all([
    qc.cancelQueries({ queryKey: ["dir", apiBase] }),
    qc.cancelQueries({ queryKey: ["summary", apiBase] }),
  ]);
  applyDeltasToCachedBrowse(qc, apiBase, deltas);
  void qc.invalidateQueries({ queryKey: ["dir", apiBase] });
  void qc.invalidateQueries({ queryKey: ["summary", apiBase] });
  void qc.invalidateQueries({ queryKey: ["resolveStat", apiBase] });
  void qc.invalidateQueries({ queryKey: ["insights", apiBase] });
}

/* The heat arithmetic itself is pure and lives in lib/heat.ts (unit-tested
   without React); re-exported here so import sites don't care. */
export { applyDirPageDeltas, applyDirPageDeltasChecked, applySummaryDeltas, applySummaryDeltasChecked };
export { cancelDirLoads, hasActiveDirLoads };
export { heatFor, heatLevel, heatText, heatTotal, hotPathSplit } from "../lib/heat";
