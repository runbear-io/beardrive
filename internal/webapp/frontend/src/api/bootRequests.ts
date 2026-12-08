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
  now?: number;
  pins?: string[];
  recents?: string[];
  drill?: string | null;
}

export type DirSystemMode = "exclude" | "include" | "only";
export type DirLoadMode = "preview" | "full";

export interface BuildDirRequestOpts {
  system?: DirSystemMode;
  foldConflicts?: boolean;
  mode?: DirLoadMode;
  cursor?: string;
}

export interface BootRequest {
  queryKey: readonly unknown[];
  url: string;
  // How the answer is read: JSON (the default), or a file's bytes decoded
  // the way the ["text", url] query decodes them (useBlob.fetchBlobText).
  kind?: "json" | "blob";
  infinite?: boolean;
}

// Bytes a text query would only refuse: images and PDFs render from their
// URL, never through a text read.
const NOT_TEXT = /\.(png|jpe?g|gif|webp|svg|avif|bmp|ico|pdf)$/i;
// An HTML file's read view is its framed page, not its source.
const HTML = /\.html?$/i;

export const SUMMARY_BATCH_SIZE = 50;
export const ROOT_DIR_LIMIT = 500;
export const FULL_DIR_LIMIT = 500;
export const NESTED_PREVIEW_LIMIT = 5;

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

export function buildProjectSummaryRequest(
  apiBase: string,
  sinceMs = 0,
): { queryKey: readonly unknown[]; url: string } {
  const sinceIso = sinceMs > 0 ? new Date(sinceMs).toISOString() : "";
  const qs = new URLSearchParams();
  if (sinceIso) qs.set("since", sinceIso);
  const qstr = qs.toString();
  return {
    queryKey: ["summary", apiBase, sinceIso] as const,
    url: apiBase + "summary" + (qstr ? "?" + qstr : ""),
  };
}

function buildPathLivenessChunkRequest(
  apiBase: string,
  chunk: readonly string[],
): { queryKey: readonly unknown[]; url: string } {
  const pathsKey = chunk.join("\0");
  const qs = new URLSearchParams();
  qs.set("paths_only", "1");
  for (const p of chunk) qs.append("path", p);
  return {
    queryKey: ["pathLiveness", apiBase, pathsKey] as const,
    url: apiBase + "summary?" + qs.toString(),
  };
}

export function buildPathLivenessBatchRequests(
  apiBase: string,
  paths: readonly string[] = [],
): { queryKey: readonly unknown[]; url: string }[] {
  const norm = normalizeSummaryPaths(paths);
  if (norm.length === 0) return [];
  const out: { queryKey: readonly unknown[]; url: string }[] = [];
  for (let i = 0; i < norm.length; i += SUMMARY_BATCH_SIZE) {
    out.push(buildPathLivenessChunkRequest(apiBase, norm.slice(i, i + SUMMARY_BATCH_SIZE)));
  }
  return out;
}

export function buildDirRequest(
  apiBase: string,
  prefix: string,
  sort: "name" | "recent",
  opts: BuildDirRequestOpts = {},
): { queryKey: readonly unknown[]; url: string } {
  const system: DirSystemMode = opts.system ?? "exclude";
  const foldConflicts = opts.foldConflicts ?? true;
  const mode: DirLoadMode = opts.mode ?? "full";
  const wireSort = mode === "preview" ? "recent" : sort;
  const limit = mode === "preview" ? NESTED_PREVIEW_LIMIT : prefix === "" ? ROOT_DIR_LIMIT : FULL_DIR_LIMIT;

  const qs = new URLSearchParams();
  if (prefix) qs.set("prefix", prefix);
  qs.set("limit", String(limit));
  qs.set("sort", wireSort);
  if (system !== "exclude") qs.set("system", system);
  if (!foldConflicts) qs.set("fold_conflicts", "0");
  if (opts.cursor) qs.set("cursor", opts.cursor);
  return {
    queryKey: ["dir", apiBase, prefix, sort, system, foldConflicts, mode] as const,
    url: apiBase + "dir?" + qs.toString(),
  };
}

export function buildResolveStatRequest(
  apiBase: string,
  path: string,
  sort: "name" | "recent",
  ancestors = true,
): { queryKey: readonly unknown[]; url: string } {
  const qs = new URLSearchParams();
  qs.set("stat", "1");
  qs.set("path", path);
  if (ancestors) {
    qs.set("ancestors", "1");
    qs.set("sort", sort);
    qs.set("nested_limit", String(NESTED_PREVIEW_LIMIT));
  }
  return {
    queryKey: ["resolveStat", apiBase, path, sort, ancestors] as const,
    url: apiBase + "resolve?" + qs.toString(),
  };
}

export function buildInsightsBaseRequest(
  apiBase: string,
  mode: "home" | "full",
  scope = "",
  days = 30,
): { queryKey: readonly unknown[]; url: string } {
  const qs = new URLSearchParams();
  if (mode === "home") {
    qs.set("mode", "home");
    return {
      queryKey: ["insights", apiBase, "home"] as const,
      url: apiBase + "insights?" + qs.toString(),
    };
  }
  if (scope) qs.set("scope", scope);
  qs.set("days", String(days));
  return {
    queryKey: ["insights", apiBase, "full", scope, days] as const,
    url: apiBase + "insights?" + qs.toString(),
  };
}

export function buildInsightsDrillRequest(
  apiBase: string,
  scope = "",
  days = 30,
  drill: string | null = null,
): { queryKey: readonly unknown[]; url: string } {
  const qs = new URLSearchParams();
  if (scope) qs.set("scope", scope);
  qs.set("days", String(days));
  if (drill !== null) qs.set("drill", drill);
  return {
    queryKey: ["insights", apiBase, "drill", scope, days, drill] as const,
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
  const activityRoot = route.view === "history" && !route.viewTarget;
  // On Activity cold boot, align `since` with `now` so mounting markAllSeen does not fire a 2nd /summary.
  const effectiveSince = activityRoot && opts.now !== undefined ? opts.now : (opts.since ?? 0);
  const summaryReq = buildProjectSummaryRequest(apiBase, effectiveSince);
  const livenessReqs = buildPathLivenessBatchRequests(apiBase, [
    ...(opts.recents ?? []),
    ...(opts.pins ?? []),
  ]);
  const out: BootRequest[] = [
    { queryKey: ["projects"], url: "/api/projects" },
    { queryKey: ["orgs"], url: "/api/orgs" },
    summaryReq,
    ...livenessReqs,
  ];
  const heat: BootRequest = { queryKey: ["heat", apiBase], url: apiBase + "heat?days=30" };

  if (route.view) {
    out.push({ ...buildDirRequest(apiBase, "", sort), infinite: true });
    if (route.viewTarget) {
      out.push(buildResolveStatRequest(apiBase, route.viewTarget, sort, true));
    }
    if (route.view === "dashboard") {
      const scope = route.viewTarget || "";
      out.push(buildInsightsBaseRequest(apiBase, "full", scope, 30));
      if (opts.drill !== undefined && opts.drill !== null) {
        out.push(buildInsightsDrillRequest(apiBase, scope, 30, opts.drill));
      }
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
      { ...buildDirRequest(apiBase, "", sort), infinite: true },
      heat,
      buildInsightsBaseRequest(apiBase, "home"),
    ];
  }

  // File or folder URL: /resolve?stat=1&ancestors=1 loads path status + all
  // sidebar ancestor DirPages (root + nested previews) in 1 RTT.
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
