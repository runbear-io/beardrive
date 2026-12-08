import type { InfiniteData, QueryClient } from "@tanstack/react-query";
import { parseRoute } from "../router";
import { HTML_EXT, MD_EXT } from "../util";
import { fetchBlobText } from "../hooks/useBlob";
import { preloadTextEditor, preloadVisualEditor } from "../components/FileView";
import { markActivityBootSeen, pinsOf, readTreeOrder, visitBaseline } from "../lib/visits";
import { recentsOf } from "../lib/recents";
import { bootRequests, buildDirRequest } from "./bootRequests";
import type { DirPage, ResolveStatResult } from "./types";

async function quietJSON<T>(url: string, signal?: AbortSignal): Promise<T> {
  const r = await fetch(url, { headers: { Accept: "application/json" }, signal });
  if (!r.ok) throw new Error(url + ": " + r.status);
  return r.json();
}

export function seedResolveAncestors(
  qc: QueryClient,
  apiBase: string,
  sort: "name" | "recent",
  ancestors: readonly DirPage[] | undefined,
): void {
  for (const p of ancestors ?? []) {
    const mode = p.prefix === "" ? "full" : "preview";
    const dirKey = buildDirRequest(apiBase, p.prefix, sort, { mode }).queryKey;
    const existing = qc.getQueryData<InfiniteData<DirPage>>(dirKey);
    // Preserve any multi-page InfiniteData the user already expanded.
    if (!existing) {
      qc.setQueryData<InfiniteData<DirPage>>(dirKey, {
        pages: [p],
        pageParams: [undefined],
      });
    }
  }
}

export function prefetchForURL(qc: QueryClient, url: string) {
  const route = parseRoute(url, "hub");
  const sort = readTreeOrder();
  const isActivityRoot = route.view === "history" && !route.viewTarget;
  const since = route.project
    ? isActivityRoot
      ? markActivityBootSeen(route.project)
      : visitBaseline(route.project)
    : 0;
  const pins = route.project ? pinsOf(route.project) : [];
  const recents = route.project ? recentsOf(route.project).map((r) => r.path) : [];
  const qi = url.indexOf("?");
  const drill = route.view === "dashboard" && qi >= 0 ? new URLSearchParams(url.slice(qi)).get("prefix") : null;
  const apiBase = route.project ? "/api/p/" + route.project + "/" : "";

  for (const { queryKey, url: u, kind, infinite } of bootRequests(route, (p) => MD_EXT.test(p), {
    sort,
    since,
    now: since,
    pins,
    recents,
    drill,
  })) {
    if (infinite) {
      void qc.prefetchInfiniteQuery({
        queryKey,
        initialPageParam: undefined as string | undefined,
        queryFn: ({ pageParam, signal }) => {
          const targetUrl = pageParam ? u + "&cursor=" + encodeURIComponent(pageParam) : u;
          return quietJSON<DirPage>(targetUrl, signal);
        },
        retry: false,
      });
      continue;
    }

    void qc.prefetchQuery({
      queryKey,
      queryFn:
        kind === "blob"
          ? ({ signal }) => fetchBlobText(u, true, signal)
          : async ({ signal }) => {
              const data = await quietJSON<unknown>(u, signal);
              if (queryKey[0] === "resolveStat" && apiBase && data && typeof data === "object") {
                seedResolveAncestors(qc, apiBase, sort, (data as ResolveStatResult).ancestors);
              }
              return data;
            },
      retry: false,
    });
  }
  // An /edit/ link opens straight into the editor: its code downloads beside
  // the bytes instead of after them.
  if (route.editing && route.path) {
    if (HTML_EXT.test(route.path)) preloadVisualEditor();
    else preloadTextEditor();
  }
}
