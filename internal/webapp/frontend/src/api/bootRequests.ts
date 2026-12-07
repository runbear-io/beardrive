// What a page load can ask the hub for before React mounts: the requests that
// depend on the URL alone. See prefetch.ts for why they start early.
//
// Import-free on purpose, so the node test runner can load it.

const PROJECT_ID = /^([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}|p-[0-9a-f]{8})$/;

export interface BootRoute {
  project?: string;
  path: string;
  view?: string;
  viewTarget?: string;
  version?: string;
  editing?: boolean;
}

export interface BootOptions {
  sort?: "name" | "recent";
  since?: number;
  pins?: string[];
  recents?: string[];
  drill?: string | null;
}

export interface BootRequest {
  queryKey: unknown[];
  url: string;
  // How the answer is read: JSON (the default), or a file's bytes decoded
  // the way the ["text", url] query decodes them (useBlob.fetchBlobText).
  kind?: "json" | "blob";
}

// Bytes a text query would only refuse: images and PDFs render from their
// URL, never through a text read.
const NOT_TEXT = /\.(png|jpe?g|gif|webp|svg|avif|bmp|ico|pdf)$/i;
// An HTML file's read view is its framed page, not its source.
const HTML = /\.html?$/i;

export const SUMMARY_BATCH_SIZE = 50;

export function normalizeSummaryPaths(paths: readonly string[]): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  for (const raw of paths) {
    if (!raw || seen.has(raw)) continue;
    seen.add(raw);
    out.push(raw);
  }
  return out.sort();
}

function buildSummaryChunkRequest(
  apiBase: string,
  sinceIso: string,
  chunk: readonly string[],
): { queryKey: unknown[]; url: string } {
  const pathsKey = chunk.join("\0");
  const qs = new URLSearchParams();
  if (sinceIso) qs.set("since", sinceIso);
  for (const p of chunk) qs.append("path", p);
  const qstr = qs.toString();
  return {
    queryKey: ["summary", apiBase, sinceIso, pathsKey],
    url: apiBase + "summary" + (qstr ? "?" + qstr : ""),
  };
}

export function buildSummaryBatchRequests(
  apiBase: string,
  sinceMs = 0,
  paths: readonly string[] = [],
): { queryKey: unknown[]; url: string }[] {
  const sinceIso = sinceMs > 0 ? new Date(sinceMs).toISOString() : "";
  const norm = normalizeSummaryPaths(paths);
  if (norm.length <= SUMMARY_BATCH_SIZE) {
    return [buildSummaryChunkRequest(apiBase, sinceIso, norm)];
  }
  const out: { queryKey: unknown[]; url: string }[] = [];
  for (let i = 0; i < norm.length; i += SUMMARY_BATCH_SIZE) {
    out.push(
      buildSummaryChunkRequest(
        apiBase,
        i === 0 ? sinceIso : "",
        norm.slice(i, i + SUMMARY_BATCH_SIZE),
      ),
    );
  }
  return out;
}

export function buildSummaryRequest(apiBase: string, sinceMs = 0, paths: readonly string[] = []): {
  queryKey: unknown[];
  url: string;
} {
  return buildSummaryBatchRequests(apiBase, sinceMs, paths)[0];
}

export function buildDirRequest(
  apiBase: string,
  prefix: string,
  sort: "name" | "recent",
  includeSystem = false,
): { queryKey: unknown[]; url: string } {
  const qs = new URLSearchParams();
  if (prefix) qs.set("prefix", prefix);
  qs.set("limit", "100");
  qs.set("sort", sort);
  if (includeSystem) qs.set("include_system", "1");
  return {
    queryKey: ["dir", apiBase, prefix, sort, includeSystem],
    url: apiBase + "dir?" + qs.toString(),
  };
}

export function buildResolveStatRequest(
  apiBase: string,
  path: string,
  sort: "name" | "recent",
  ancestors = true,
): { queryKey: unknown[]; url: string } {
  const qs = new URLSearchParams();
  qs.set("stat", "1");
  qs.set("path", path);
  if (ancestors) {
    qs.set("ancestors", "1");
    qs.set("sort", sort);
  }
  return {
    queryKey: ["resolveStat", apiBase, path, sort, ancestors],
    url: apiBase + "resolve?" + qs.toString(),
  };
}

export function buildInsightsRequest(
  apiBase: string,
  mode: "home" | "full",
  scope = "",
  days = 30,
  drill: string | null = null,
): { queryKey: unknown[]; url: string } {
  const qs = new URLSearchParams();
  if (mode === "home") {
    qs.set("mode", "home");
    return {
      queryKey: ["insights", apiBase, "home", "", 30, null],
      url: apiBase + "insights?" + qs.toString(),
    };
  }
  if (scope) qs.set("scope", scope);
  qs.set("days", String(days));
  if (drill !== null) qs.set("drill", drill);
  return {
    queryKey: ["insights", apiBase, "full", scope, days, drill],
    url: apiBase + "insights?" + qs.toString(),
  };
}

export function bootRequests(
  route: BootRoute,
  isMarkdown: (path: string) => boolean,
  opts: BootOptions = {},
): BootRequest[] {
  if (!route.project || !PROJECT_ID.test(route.project)) return [];
  const apiBase = "/api/p/" + route.project + "/";
  const sort = opts.sort === "recent" ? "recent" : "name";
  const summaryReqs = buildSummaryBatchRequests(apiBase, opts.since ?? 0, [...(opts.recents ?? []), ...(opts.pins ?? [])]);
  const out: BootRequest[] = [
    { queryKey: ["projects"], url: "/api/projects" },
    { queryKey: ["orgs"], url: "/api/orgs" },
    ...summaryReqs,
  ];
  const heat: BootRequest = { queryKey: ["heat", apiBase], url: apiBase + "heat?days=30" };

  if (route.view) {
    out.push(buildDirRequest(apiBase, "", sort, false));
    if (route.viewTarget) {
      out.push(buildResolveStatRequest(apiBase, route.viewTarget, sort, true));
    }
    if (route.view === "dashboard") {
      const scope = route.viewTarget || "";
      out.push(buildInsightsRequest(apiBase, "full", scope, 30, opts.drill ?? null));
      out.push({ queryKey: ["heatDevices", apiBase], url: apiBase + "heat?by=device&days=30" });
      return out;
    }
    return [...out, heat];
  }

  const path = route.path;
  if (!path) {
    // Project Home: root /dir, /heat, and compact /insights?mode=home.
    return [
      ...out,
      buildDirRequest(apiBase, "", sort, false),
      heat,
      buildInsightsRequest(apiBase, "home"),
    ];
  }

  // File or folder URL: /resolve?stat=1&ancestors=1 loads path status + all
  // sidebar ancestor DirPages (including folder's own DirPage when dir) in 1 RTT.
  const resolveStat = buildResolveStatRequest(apiBase, path, sort, true);
  if (route.version) {
    const q = encodeURIComponent(path);
    const md = isMarkdown(path);
    if (md) {
      return [
        ...out,
        resolveStat,
        { queryKey: ["render", apiBase, path, route.version], url: apiBase + "render?path=" + q + "&sha=" + encodeURIComponent(route.version) },
        heat,
      ];
    }
    return [...out, resolveStat, heat];
  }

  const q = encodeURIComponent(path);
  const md = isMarkdown(path);
  const fileURL = apiBase + "file?path=" + q;
  const text: BootRequest = { kind: "blob", queryKey: ["text", fileURL], url: fileURL };
  const render: BootRequest = { queryKey: ["render", apiBase, path, ""], url: apiBase + "render?path=" + q };
  const comments: BootRequest = { queryKey: ["comments", apiBase, "file", path], url: apiBase + "comments?status=all&path=" + q };

  if (route.editing) {
    const seed = NOT_TEXT.test(path) ? [] : [text];
    return md ? [...out, resolveStat, ...seed, render, comments, heat] : [...out, resolveStat, ...seed, heat];
  }
  if (md) return [...out, resolveStat, render, heat, comments, text];
  if (NOT_TEXT.test(path) || HTML.test(path) || !/\.[A-Za-z0-9]+$/.test(path.split("/").pop() || "")) {
    return [...out, resolveStat, heat];
  }
  return [...out, resolveStat, text, heat];
}
