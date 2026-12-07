import type { QueryClient } from "@tanstack/react-query";
import { parseRoute } from "../router";
import { HTML_EXT, MD_EXT } from "../util";
import { fetchBlobText } from "../hooks/useBlob";
import { preloadTextEditor, preloadVisualEditor } from "../components/FileView";
import { pinsOf, readTreeOrder, visitBaseline } from "../lib/visits";
import { recentsOf } from "../lib/recents";
import { bootRequests, buildDirRequest } from "./bootRequests";
import type { ResolveStatResult } from "./types";

/* A shared link is a cold page load, and each request the page needs used to
   wait for the one before it. The URL already names the project and the
   file, so the requests that depend only on the URL start here, before React
   mounts, under the query keys the hooks use. A hook that mounts later joins
   the request in flight instead of starting its own.

   Config is not among them: its query function is what sends a signed-out
   visitor to the login page, and answering it from here would skip that.

   Nothing here can navigate. A failed request is left in the cache as an
   error, which a mounting hook refetches through getJSON, so the sign-in
   redirect and its loop guard stay where they are. A file's bytes go through
   fetchBlobText — the same decoder the ["text", url] query uses, so the cache
   holds one shape under that key whoever filled it. */

async function quietJSON<T>(url: string, signal?: AbortSignal): Promise<T> {
  const r = await fetch(url, { headers: { Accept: "application/json" }, signal });
  if (!r.ok) throw new Error(url + ": " + r.status);
  return r.json();
}

export function prefetchForURL(qc: QueryClient, url: string) {
  const route = parseRoute(url, "hub");
  const sort = readTreeOrder();
  const since = route.project ? visitBaseline(route.project) : 0;
  const pins = route.project ? pinsOf(route.project) : [];
  const recents = route.project ? recentsOf(route.project).map((r) => r.path) : [];
  const qi = url.indexOf("?");
  const drill = route.view === "dashboard" && qi >= 0 ? new URLSearchParams(url.slice(qi)).get("prefix") : null;
  const apiBase = route.project ? "/api/p/" + route.project + "/" : "";

  for (const { queryKey, url: u, kind } of bootRequests(route, (p) => MD_EXT.test(p), { sort, since, pins, recents, drill })) {
    void qc.prefetchQuery({
      queryKey,
      queryFn:
        kind === "blob"
          ? ({ signal }) => fetchBlobText(u, true, signal)
          : async ({ signal }) => {
              const data = await quietJSON<unknown>(u, signal);
              if (queryKey[0] === "resolveStat" && apiBase && data && typeof data === "object") {
                const res = data as ResolveStatResult;
                for (const p of res.ancestors ?? []) {
                  const dirKey = buildDirRequest(apiBase, p.prefix, sort, false).queryKey;
                  if (!qc.getQueryData(dirKey)) qc.setQueryData(dirKey, p);
                }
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
