import type { ChangeFileDelta, DirListDir, DirListFile, DirPage, SummaryConflict, SummaryResult } from "../api/types";
import { parseConflict } from "./conflict.ts";

// What the sidebar tree shows, as pure functions over per-directory DirPages
// and SummaryResult so the rules are testable without React (treeview.test.ts):
//   - conflict copies never appear as siblings; their original carries a count
//   - housekeeping files are folded into one collapsed "System files" group
//   - folders paginate via cursor ("Load more")
//   - folders report how many files under them changed since a baseline ("N new")

// Names that are plumbing rather than content. Matched against the base name.
export const SYSTEM_FILE_PATTERNS: RegExp[] = [/^\./, /^_lint\.py$/];

export function isSystemName(name: string): boolean {
  return SYSTEM_FILE_PATTERNS.some((re) => re.test(name));
}

// The expansion key of a folder's System files group. NUL cannot occur in a
// path, so it never collides with a real folder in the same expanded set.
export function systemKey(parent: string): string {
  return "\u0000sys:" + parent;
}

export type TreeOrder = "name" | "recent";

export type TreeRow =
  | {
      kind: "node";
      name: string;
      path: string;
      dir: boolean;
      link?: string;
      depth: number;
      conflicts: number;
      fresh: number;
      itemCount?: number;
    }
  | { kind: "system"; parent: string; prefix: string; depth: number; count?: number; open: boolean }
  | { kind: "more"; parent: string; prefix: string; depth: number; remaining: number; includeSystem?: boolean };

export function treeRowKey(r: TreeRow): string {
  if (r.kind === "node") return r.path;
  if (r.kind === "more" && r.includeSystem) return "more-sys:" + r.prefix;
  return r.kind + ":" + r.prefix;
}

const tsOf = (s?: string) => (s ? Date.parse(s) || 0 : 0);

// The folder a path lives in, with a trailing slash ("" at the root).
export function parentOf(path: string): string {
  const i = path.lastIndexOf("/");
  return i < 0 ? "" : path.slice(0, i + 1);
}

// Every directory prefix (trailing slash) containing `path`, shallowest first.
export function ancestorPrefixesOf(path: string): string[] {
  const out: string[] = [];
  let off = 0;
  for (;;) {
    const slash = path.indexOf("/", off);
    if (slash < 0) break;
    out.push(path.slice(0, slash + 1));
    off = slash + 1;
  }
  return out;
}

export function buildDirRows(opts: {
  dirPages: Map<string, DirPage>;
  sysDirPages?: Map<string, DirPage>;
  summary?: SummaryResult;
  expanded: Set<string>;
  order?: TreeOrder;
  keep?: string;
  keepEntry?: DirListFile | DirListDir;
  keepIsDir?: boolean;
}): TreeRow[] {
  const { dirPages, sysDirPages, summary, expanded, order = "name", keep = "", keepEntry, keepIsDir } = opts;
  const out: TreeRow[] = [];
  const freshDirs = summary?.fresh_dirs;

  const emitNode = (
    item: { name: string; path: string; dir: boolean; link?: string; conflict_count?: number; item_count?: number },
    depth: number,
  ) => {
    const fresh = item.dir ? (freshDirs?.[item.path + "/"] ?? 0) : 0;
    const conflicts = item.dir ? 0 : item.conflict_count ?? 0;
    out.push({
      kind: "node",
      name: item.name,
      path: item.path,
      dir: item.dir,
      link: item.dir ? undefined : item.link,
      depth,
      conflicts,
      fresh,
      itemCount: item.dir ? item.item_count : undefined,
    });
    if (item.dir && expanded.has(item.path)) {
      level(item.path + "/", depth + 1);
    }
  };

  const level = (prefix: string, depth: number) => {
    const page = dirPages.get(prefix);
    if (!page) return;
    const parentNoSlash = prefix ? prefix.slice(0, -1) : "";
    const dirs = page.dirs.filter((d) => !isSystemName(d.name));
    const files = page.files.filter((f) => !isSystemName(f.name));

    // Ensure a deep-linked `keep` item past page 1 remains reachable in the tree.
    if (keep && keep.startsWith(prefix)) {
      const tail = keep.slice(prefix.length);
      const slash = tail.indexOf("/");
      if (slash >= 0) {
        const seg = tail.slice(0, slash);
        const childPath = prefix + seg;
        if (!isSystemName(seg) && !dirs.some((d) => d.path === childPath)) {
          const sub = dirPages.get(childPath + "/");
          dirs.push({
            name: seg,
            path: childPath,
            item_count: sub ? sub.dir_count + sub.file_count : 0,
          });
        }
      } else if (tail && !isSystemName(tail)) {
        if (keepIsDir) {
          if (!dirs.some((d) => d.path === keep)) {
            const sub = dirPages.get(keep + "/");
            dirs.push({
              name: tail,
              path: keep,
              item_count: sub ? sub.dir_count + sub.file_count : 0,
              time: keepEntry?.time,
            });
          }
        } else if (!files.some((f) => f.path === keep)) {
          const c = parseConflict(keep);
          const origInPage = c && files.some((f) => f.path === c.original);
          if (!origInPage) {
            const fe = keepEntry as DirListFile | undefined;
            files.push({
              name: tail,
              path: keep,
              size: fe?.size,
              time: fe?.time,
              user: fe?.user,
              user_name: fe?.user_name,
              author: fe?.author,
              device: fe?.device,
              link: fe?.link,
              conflict_count: fe?.conflict_count,
            });
          }
        }
      }
    }

    if (order === "recent") {
      const mixed = [
        ...dirs.map((d) => ({ ...d, dir: true as const })),
        ...files.map((f) => ({ ...f, dir: false as const })),
      ].sort(
        (a, b) =>
          tsOf(b.time) - tsOf(a.time) ||
          (a.dir === b.dir ? (a.path < b.path ? -1 : a.path > b.path ? 1 : 0) : a.dir ? -1 : 1),
      );
      for (const item of mixed) emitNode(item, depth);
    } else {
      for (const d of dirs) emitNode({ ...d, dir: true }, depth);
      for (const f of files) emitNode({ ...f, dir: false }, depth);
    }

    if (page.has_more) {
      const shown = page.dirs.length + page.files.length;
      const total = page.dir_count + page.file_count;
      out.push({
        kind: "more",
        parent: parentNoSlash,
        prefix,
        depth,
        remaining: Math.max(1, total - shown),
      });
    }

    if (page.has_system) {
      const key = systemKey(parentNoSlash);
      const open = expanded.has(key);
      const sysPage = sysDirPages?.get(prefix);
      const sysDirs = sysPage ? sysPage.dirs.filter((d) => isSystemName(d.name)) : [];
      const sysFiles = sysPage ? sysPage.files.filter((f) => isSystemName(f.name)) : [];
      const count = sysPage ? sysDirs.length + sysFiles.length : undefined;
      out.push({ kind: "system", parent: parentNoSlash, prefix, depth, count, open });
      if (open && sysPage) {
        for (const d of sysDirs) emitNode({ ...d, dir: true }, depth + 1);
        for (const f of sysFiles) emitNode({ ...f, dir: false }, depth + 1);
        if (sysPage.has_more) {
          const shown = sysPage.dirs.length + sysPage.files.length;
          const total = sysPage.dir_count + sysPage.file_count;
          out.push({
            kind: "more",
            parent: parentNoSlash,
            prefix,
            depth: depth + 1,
            remaining: Math.max(0, total - shown),
            includeSystem: true,
          });
        }
      }
    }
  };

  level("", 0);
  return out;
}

export function mergeDirPages(prev: DirPage | undefined, next: DirPage): DirPage {
  if (!prev) return next;
  const dirs = prev.dirs.slice();
  const seenDirs = new Set(dirs.map((d) => d.path));
  for (const d of next.dirs) {
    if (!seenDirs.has(d.path)) {
      seenDirs.add(d.path);
      dirs.push(d);
    }
  }
  const files = prev.files.slice();
  const seenFiles = new Set(files.map((f) => f.path));
  for (const f of next.files) {
    if (!seenFiles.has(f.path)) {
      seenFiles.add(f.path);
      files.push(f);
    }
  }
  return {
    prefix: next.prefix,
    dir_count: next.dir_count,
    file_count: next.file_count,
    has_system: next.has_system || prev.has_system,
    dirs,
    files,
    has_more: next.has_more,
    next_cursor: next.next_cursor,
  };
}

function cmpDirByOrder(a: DirListDir, b: DirListDir, sortOrder: TreeOrder): number {
  if (sortOrder === "recent") {
    const dt = tsOf(b.time) - tsOf(a.time);
    if (dt !== 0) return dt;
  }
  return a.path < b.path ? -1 : a.path > b.path ? 1 : 0;
}

function cmpFileByOrder(a: DirListFile, b: DirListFile, sortOrder: TreeOrder): number {
  if (sortOrder === "recent") {
    const dt = tsOf(b.time) - tsOf(a.time);
    if (dt !== 0) return dt;
  }
  return a.path < b.path ? -1 : a.path > b.path ? 1 : 0;
}

export interface DirDeltaResult {
  page: DirPage;
  needsInvalidate: boolean;
}

export function applyDirPageDeltasChecked(
  page: DirPage,
  deltas: ChangeFileDelta[],
  sortOrder: TreeOrder,
  includeSystem: boolean,
): DirDeltaResult {
  if (!deltas.length) return { page, needsInvalidate: false };
  let dirs: DirListDir[] | null = null;
  let files: DirListFile[] | null = null;
  let dirCount = page.dir_count;
  let fileCount = page.file_count;
  let hasSystem = page.has_system;
  let changed = false;
  let needsInvalidate = false;

  const ensureDirs = () => (dirs ??= page.dirs.slice());
  const ensureFiles = () => (files ??= page.files.slice());
  const curDirs = () => dirs ?? page.dirs;
  const curFiles = () => files ?? page.files;

  for (const d of deltas) {
    if (!d.path.startsWith(page.prefix)) continue;
    const tail = d.path.slice(page.prefix.length);
    if (!tail) continue;
    const slash = tail.indexOf("/");
    if (slash < 0) {
      // Direct file child of page.prefix
      const sys = isSystemName(tail);
      if (d.op === "put") {
        if (sys && !includeSystem) {
          if (!hasSystem) {
            hasSystem = true;
            changed = true;
          }
          continue;
        }
        const c = parseConflict(d.path);
        if (c) {
          const origIdx = curFiles().findIndex((f) => f.path === c.original);
          if (origIdx >= 0) {
            const list = ensureFiles();
            const orig = list[origIdx];
            list[origIdx] = { ...orig, conflict_count: (orig.conflict_count ?? 0) + 1 };
            changed = true;
            continue;
          }
          if (page.has_more) {
            // Original might live on an unloaded page; do not render conflict copy as sibling or bump file_count.
            needsInvalidate = true;
            continue;
          }
        }
        const idx = curFiles().findIndex((f) => f.path === d.path);
        if (idx < 0 && page.has_more) {
          // Avoid double-counting an existing file that lives on an unloaded page.
          needsInvalidate = true;
          continue;
        }
        const nextFile: DirListFile = {
          name: tail,
          path: d.path,
          size: d.size,
          time: d.time,
          user: d.user,
          user_name: d.user_name,
          author: d.author,
          device: d.device,
          link: d.link,
        };
        const list = ensureFiles();
        if (idx >= 0) {
          list[idx] = { ...nextFile, conflict_count: list[idx].conflict_count };
        } else {
          list.push(nextFile);
          fileCount++;
        }
        list.sort((a, b) => cmpFileByOrder(a, b, sortOrder));
        changed = true;
      } else if (d.op === "delete") {
        const idx = curFiles().findIndex((f) => f.path === d.path);
        if (idx >= 0) {
          const hadConflicts = (curFiles()[idx].conflict_count ?? 0) > 0;
          ensureFiles().splice(idx, 1);
          fileCount = Math.max(0, fileCount - 1);
          changed = true;
          if (hadConflicts) needsInvalidate = true;
        } else {
          const c = parseConflict(d.path);
          if (c) {
            const origIdx = curFiles().findIndex((f) => f.path === c.original);
            if (origIdx >= 0) {
              const list = ensureFiles();
              const orig = list[origIdx];
              const nextCnt = Math.max(0, (orig.conflict_count ?? 1) - 1);
              list[origIdx] = { ...orig, conflict_count: nextCnt || undefined };
              changed = true;
            } else if (page.has_more) {
              needsInvalidate = true;
            }
          } else if (page.has_more) {
            needsInvalidate = true;
          }
        }
      }
    } else {
      // Descendant under a direct subdirectory of page.prefix
      const seg = tail.slice(0, slash);
      const childDirPath = page.prefix + seg;
      const sys = isSystemName(seg);
      if (d.op === "put") {
        if (sys && !includeSystem) {
          if (!hasSystem) {
            hasSystem = true;
            changed = true;
          }
          continue;
        }
        const idx = curDirs().findIndex((dir) => dir.path === childDirPath);
        if (idx >= 0) {
          const list = ensureDirs();
          const cur = list[idx];
          const newer = tsOf(d.time) > tsOf(cur.time);
          const isDirectChild = !tail.slice(slash + 1).includes("/");
          list[idx] = {
            ...cur,
            time: newer ? d.time : cur.time,
            item_count: isDirectChild ? Math.max(1, cur.item_count) : cur.item_count,
          };
          if (sortOrder === "recent" && newer) {
            list.sort((a, b) => cmpDirByOrder(a, b, sortOrder));
          }
          changed = true;
        } else if (!page.has_more) {
          const list = ensureDirs();
          list.push({
            name: seg,
            path: childDirPath,
            item_count: 1,
            time: d.time,
          });
          dirCount++;
          list.sort((a, b) => cmpDirByOrder(a, b, sortOrder));
          changed = true;
        } else {
          // Unseen subdir on a paginated page may already live on page 2+ (e.g. sort=recent).
          needsInvalidate = true;
        }
      } else if (d.op === "delete") {
        const idx = curDirs().findIndex((dir) => dir.path === childDirPath);
        if (idx >= 0 || page.has_more || (sys && !includeSystem)) {
          // Deleting inside a subdir can empty it (ghost folder) or change item_count/latest time.
          needsInvalidate = true;
        }
      }
    }
  }

  if (!changed) return { page, needsInvalidate };
  return {
    page: {
      ...page,
      dir_count: dirCount,
      file_count: fileCount,
      has_system: hasSystem,
      dirs: dirs ?? page.dirs,
      files: files ?? page.files,
    },
    needsInvalidate,
  };
}

export function applyDirPageDeltas(
  page: DirPage,
  deltas: ChangeFileDelta[],
  sortOrder: TreeOrder,
  includeSystem: boolean,
): DirPage {
  return applyDirPageDeltasChecked(page, deltas, sortOrder, includeSystem).page;
}

export interface SummaryDeltaResult {
  summary: SummaryResult;
  needsInvalidate: boolean;
}

export function applySummaryDeltasChecked(
  summary: SummaryResult,
  deltas: ChangeFileDelta[],
  sinceMs: number,
): SummaryDeltaResult {
  if (!deltas.length) return { summary, needsInvalidate: false };
  let latestTime = summary.latest_time;
  let conflicts: SummaryConflict[] | null = null;
  let files: Record<string, SummaryResult["files"][string]> | null = null;
  let freshDirs: Record<string, number> | null = null;
  let fileCount = summary.file_count;
  let changed = false;
  let needsInvalidate = false;

  const ensureConflicts = () => (conflicts ??= summary.conflicts.slice());
  const ensureFiles = () => (files ??= { ...summary.files });
  const ensureFreshDirs = () => (freshDirs ??= { ...(summary.fresh_dirs ?? {}) });

  for (const d of deltas) {
    if (d.op === "put") {
      if (d.time && tsOf(d.time) > tsOf(latestTime)) {
        latestTime = d.time;
        changed = true;
      }
      const c = parseConflict(d.path);
      if (c) {
        const list = ensureConflicts();
        const idx = list.findIndex((x) => x.path === d.path);
        const item: SummaryConflict = {
          path: d.path,
          original: c.original,
          device: d.device || c.device,
          time: d.time,
        };
        if (idx >= 0) list[idx] = item;
        else list.push(item);
        changed = true;
      }
      if (Object.hasOwn(summary.files, d.path)) {
        const fMap = ensureFiles();
        if (!fMap[d.path]?.live) fileCount++;
        fMap[d.path] = {
          live: true,
          user: d.user,
          user_name: d.user_name,
          author: d.author,
          time: d.time,
          size: d.size,
        };
        changed = true;
      } else if (fileCount === 0) {
        needsInvalidate = true;
      }
      const evMs = d.time ? tsOf(d.time) : Date.now();
      const ancestors = ancestorPrefixesOf(d.path);
      if (sinceMs > 0 && evMs >= sinceMs && summary.fresh_dirs !== undefined && ancestors.length > 0) {
        const fd = ensureFreshDirs();
        for (const anc of ancestors) {
          fd[anc] = (fd[anc] ?? 0) + 1;
        }
        changed = true;
        // SummaryResult does not track which individual files were already counted in fresh_dirs;
        // revalidate against SQL so repeat edits cannot overcount "N new".
        needsInvalidate = true;
      }
    } else if (d.op === "delete") {
      needsInvalidate = true;
      const cIdx = (conflicts ?? summary.conflicts).findIndex((x) => x.path === d.path);
      if (cIdx >= 0) {
        ensureConflicts().splice(cIdx, 1);
        changed = true;
      }
      if (Object.hasOwn(summary.files, d.path)) {
        const fMap = ensureFiles();
        if (fMap[d.path]?.live) fileCount = Math.max(0, fileCount - 1);
        fMap[d.path] = { live: false };
        changed = true;
      }
    }
  }

  if (!changed) return { summary, needsInvalidate };
  return {
    summary: {
      ...summary,
      file_count: fileCount,
      latest_time: latestTime,
      conflicts: conflicts ?? summary.conflicts,
      files: files ?? summary.files,
      fresh_dirs: freshDirs ?? summary.fresh_dirs,
    },
    needsInvalidate,
  };
}

export function applySummaryDeltas(
  summary: SummaryResult,
  deltas: ChangeFileDelta[],
  sinceMs: number,
): SummaryResult {
  return applySummaryDeltasChecked(summary, deltas, sinceMs).summary;
}
