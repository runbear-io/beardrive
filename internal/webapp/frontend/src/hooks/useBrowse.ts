import { useMemo, useRef } from "react";
import {
  keepPreviousData,
  useInfiniteQuery,
  useQueries,
  useQuery,
  useQueryClient,
  type InfiniteData,
  type QueryClient,
} from "@tanstack/react-query";
import { getJSON } from "../api/http";
import {
  buildDirRequest,
  buildInsightsBaseRequest,
  buildInsightsDrillRequest,
  buildPathLivenessBatchRequests,
  buildProjectSummaryRequest,
  buildResolveStatRequest,
  type BuildDirRequestOpts,
  type DirLoadMode,
  type DirSystemMode,
} from "../api/bootRequests";
import { seedResolveAncestors } from "../api/prefetch";
import type {
  DirPage,
  HeatMap,
  HistoryEntry,
  InsightsResponse,
  ResolveStatResult,
  SummaryFile,
  SummaryResult,
} from "../api/types";
import { localWrites } from "../lib/collabroute";
import { parseConflict } from "../lib/conflict";
import { ancestorPrefixesOf, flattenDirPages, parentOf, type TreeOrder } from "../lib/treeview";

export function dirQueryKey(
  apiBase: string,
  prefix: string,
  sort: TreeOrder,
  opts: { system?: DirSystemMode; foldConflicts?: boolean; mode?: DirLoadMode } = {},
) {
  return buildDirRequest(apiBase, prefix, sort, opts).queryKey;
}

export function projectSummaryQueryKey(apiBase: string, sinceMs = 0) {
  return buildProjectSummaryRequest(apiBase, sinceMs).queryKey;
}

export function resolveStatQueryKey(
  apiBase: string,
  path: string,
  sort: TreeOrder,
  ancestors = true,
) {
  return buildResolveStatRequest(apiBase, path, sort, ancestors).queryKey;
}

export function insightsBaseQueryKey(
  apiBase: string,
  mode: "home" | "full",
  scope = "",
  days = 30,
) {
  return buildInsightsBaseRequest(apiBase, mode, scope, days).queryKey;
}

export function insightsDrillQueryKey(
  apiBase: string,
  scope = "",
  days = 30,
  drill: string | null = null,
) {
  return buildInsightsDrillRequest(apiBase, scope, days, drill).queryKey;
}

// Single paginated directory infinite query (/api/p/{id}/dir).
export function useDirInfinite(
  apiBase: string,
  prefix: string,
  sort: TreeOrder,
  opts: BuildDirRequestOpts = {},
  enabled = true,
  fallbackPlaceholder?: DirPage,
) {
  const system: DirSystemMode = opts.system ?? "exclude";
  const foldConflicts = opts.foldConflicts ?? true;
  const mode: DirLoadMode = opts.mode ?? "full";
  const req = buildDirRequest(apiBase, prefix, sort, { system, foldConflicts, mode });

  const q = useInfiniteQuery<DirPage, Error, InfiniteData<DirPage>, readonly unknown[], string | undefined>({
    queryKey: req.queryKey,
    initialPageParam: undefined,
    queryFn: ({ pageParam, signal }) => {
      const url = buildDirRequest(apiBase, prefix, sort, {
        system,
        foldConflicts,
        mode,
        cursor: pageParam,
      }).url;
      return getJSON<DirPage>(url, signal);
    },
    getNextPageParam: (last) => (last.has_more && last.next_cursor ? last.next_cursor : undefined),
    enabled: enabled && !!apiBase,
    staleTime: 60_000,
    refetchInterval: 300_000,
    refetchIntervalInBackground: false,
    placeholderData: (prev, prevQuery) => {
      if (
        prev &&
        prevQuery &&
        prevQuery.queryKey[0] === "dir" &&
        prevQuery.queryKey[1] === apiBase &&
        prevQuery.queryKey[2] === prefix
      ) {
        return prev;
      }
      if (fallbackPlaceholder) {
        return { pages: [fallbackPlaceholder], pageParams: [undefined] };
      }
      return undefined;
    },
  });

  const page = useMemo(() => flattenDirPages(q.data?.pages), [q.data]);
  return {
    page,
    hasNextPage: !!q.hasNextPage,
    isFetchingNextPage: q.isFetchingNextPage,
    fetchNextPage: q.fetchNextPage,
  };
}

/* Lightweight project summary (/summary): total file count, latest edit time,
   active conflicts, and fresh directory counts since `sinceMs`.
   Decoupled from per-path liveness so opening files or toggling pins never
   resets Home or project summary identity.
   5-minute refetchInterval is insurance against a quietly dead SSE stream. */
export function useProjectSummary(
  apiBase: string,
  sinceMs = 0,
  enabled = true,
): SummaryResult | undefined {
  const req = buildProjectSummaryRequest(apiBase, sinceMs);
  const q = useQuery({
    queryKey: req.queryKey,
    queryFn: ({ signal }) => getJSON<SummaryResult>(req.url, signal),
    enabled: enabled && !!apiBase,
    placeholderData: keepPreviousData,
    refetchInterval: 300_000,
    refetchIntervalInBackground: false,
  });
  return q.data;
}

// Per-path liveness checks (/summary?paths_only=1&path=...) in batches of 50.
export function usePathLiveness(
  apiBase: string,
  paths: readonly string[] = [],
  enabled = true,
): Record<string, SummaryFile> | undefined {
  const reqs = useMemo(
    () => buildPathLivenessBatchRequests(apiBase, paths),
    [apiBase, paths],
  );
  const results = useQueries({
    queries: reqs.map((req) => ({
      queryKey: req.queryKey,
      queryFn: ({ signal }: { signal: AbortSignal }) => getJSON<SummaryResult>(req.url, signal),
      enabled: enabled && !!apiBase,
      placeholderData: keepPreviousData,
      refetchInterval: 300_000,
      refetchIntervalInBackground: false,
    })),
  });
  const lastFilesRef = useRef<{ apiBase: string; files: Record<string, SummaryFile> }>({
    apiBase,
    files: Object.create(null),
  });
  if (lastFilesRef.current.apiBase !== apiBase) {
    lastFilesRef.current = { apiBase, files: Object.create(null) };
  }

  return useMemo(() => {
    if (reqs.length === 0) return undefined;
    const merged: Record<string, SummaryFile> = Object.create(null);
    let anyLoaded = false;
    for (let i = 0; i < results.length; i++) {
      const files = results[i]?.data?.files;
      if (files) {
        anyLoaded = true;
        Object.assign(merged, files);
      }
    }
    if (!anyLoaded) {
      return Object.keys(lastFilesRef.current.files).length > 0 ? lastFilesRef.current.files : undefined;
    }
    const next: Record<string, SummaryFile> = { ...lastFilesRef.current.files, ...merged };
    if (results.every((r) => !!r.data)) {
      lastFilesRef.current = { apiBase, files: merged };
    }
    return next;
  }, [apiBase, reqs.length, results]);
}

// Resolve path status + optional sidebar ancestor DirPages (nested_limit=5) in 1 RTT.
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
      seedResolveAncestors(qc, apiBase, sort, res.ancestors);
      return res;
    },
    enabled: enabled && !!apiBase && !!path,
    staleTime: 60_000,
  });
}

// Server-computed base Insights metrics (/api/p/{id}/insights without drill).
export function useInsightsBase(
  apiBase: string,
  scope = "",
  days = 30,
  enabled = true,
) {
  const req = buildInsightsBaseRequest(apiBase, "full", scope, days);
  return useQuery({
    queryKey: req.queryKey,
    queryFn: ({ signal }) => getJSON<InsightsResponse>(req.url, signal),
    enabled: enabled && !!apiBase,
    placeholderData: keepPreviousData,
    staleTime: 60_000,
  });
}

// Separate Treemap file-drilldown query so drilling never unmounts Insights.
export function useInsightsDrill(
  apiBase: string,
  scope = "",
  days = 30,
  drill: string | null = null,
  enabled = true,
) {
  const req = buildInsightsDrillRequest(apiBase, scope, days, drill);
  return useQuery({
    queryKey: req.queryKey,
    queryFn: ({ signal }) => getJSON<InsightsResponse>(req.url, signal),
    enabled: enabled && !!apiBase && drill !== null,
    placeholderData: keepPreviousData,
    staleTime: 60_000,
  });
}

// Compact Home summary slice from /insights?mode=home (stale_hot, reads_by_folder).
export function useHomeInsights(apiBase: string, enabled = true): InsightsResponse | undefined {
  const req = buildInsightsBaseRequest(apiBase, "home");
  const q = useQuery({
    queryKey: req.queryKey,
    queryFn: ({ signal }) => getJSON<InsightsResponse>(req.url, signal),
    enabled: enabled && !!apiBase,
    placeholderData: keepPreviousData,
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

export function affectedDirPrefixes(paths: readonly string[]): Set<string> {
  const prefixes = new Set<string>();
  for (const p of paths) {
    if (!p) continue;
    prefixes.add(parentOf(p));
    for (const a of ancestorPrefixesOf(p)) prefixes.add(a);
    const conflict = parseConflict(p);
    if (conflict) {
      prefixes.add(parentOf(conflict.original));
      for (const a of ancestorPrefixesOf(conflict.original)) prefixes.add(a);
    }
  }
  return prefixes;
}

// Cancel in-flight reads predating a local mutation, then invalidate affected caches cleanly.
export async function revalidateBrowsePaths(
  qc: QueryClient,
  apiBase: string,
  paths: readonly string[] = [],
): Promise<void> {
  const prefixes = affectedDirPrefixes(paths);
  // Mac app: these writes land on the hub, but this window reads the LOCAL
  // copy, which only catches up when the sync engine next pulls (its remote
  // interval is 10 s). Refetching now alone left a resolved conflict's
  // banner and "· 1 conflict" badge up until a reload, so look again once
  // the pull has had time to land.
  if (localWrites) {
    for (const ms of [4_000, 13_000]) window.setTimeout(() => invalidateBrowse(qc, apiBase, prefixes), ms);
  }
  await Promise.all([
    qc.cancelQueries({ queryKey: ["dir", apiBase] }),
    qc.cancelQueries({ queryKey: ["summary", apiBase] }),
    qc.cancelQueries({ queryKey: ["pathLiveness", apiBase] }),
  ]);
  invalidateBrowse(qc, apiBase, prefixes);
}

function invalidateBrowse(qc: QueryClient, apiBase: string, prefixes: ReadonlySet<string>) {
  if (prefixes.size === 0) {
    void qc.invalidateQueries({ queryKey: ["dir", apiBase] });
  } else {
    void qc.invalidateQueries({
      predicate: (q) =>
        q.queryKey[0] === "dir" &&
        q.queryKey[1] === apiBase &&
        typeof q.queryKey[2] === "string" &&
        prefixes.has(q.queryKey[2]),
    });
  }
  void qc.invalidateQueries({ queryKey: ["summary", apiBase] });
  void qc.invalidateQueries({ queryKey: ["pathLiveness", apiBase] });
  void qc.invalidateQueries({ queryKey: ["resolveStat", apiBase] });
  void qc.invalidateQueries({ queryKey: ["search"] });
  void qc.invalidateQueries({ queryKey: ["insights", apiBase] });
}

export { heatFor, heatLevel, heatText, heatTotal, hotPathSplit } from "../lib/heat";
