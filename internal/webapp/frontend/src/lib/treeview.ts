import type { DirListDir, DirListFile, DirPage, SummaryResult } from "../api/types";
import { parseConflict } from "./conflict.ts";

// What the sidebar tree shows, as pure functions over per-directory DirPages
// and SummaryResult so the rules are testable without React (treeview.test.ts):
//   - conflict copies never appear as siblings; their original carries a count
//   - housekeeping files are folded into one collapsed "System files" group
//   - nested folders start as a recent-5 preview ("Show N more" expands in 1 click)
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

// ASCII-only lowercase, matching Go opstore_browse.go asciiLower/asciiLowerCmp:
// '_' < 'a', "foo" < "foo-bar", no ICU locale reordering.
export function asciiLower(s: string): string {
  let out = "";
  for (let i = 0; i < s.length; i++) {
    const c = s.charCodeAt(i);
    if (c >= 65 && c <= 90) {
      out += String.fromCharCode(c + 32);
    } else {
      out += s[i];
    }
  }
  return out;
}

export function asciiLowerCmp(a: string, b: string): number {
  const la = asciiLower(a);
  const lb = asciiLower(b);
  if (la !== lb) return la < lb ? -1 : 1;
  return a < b ? -1 : a > b ? 1 : 0;
}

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

// Combine paginated DirPages from TanStack InfiniteData into one flat view.
export function flattenDirPages(pages: readonly DirPage[] | undefined): DirPage | undefined {
  if (!pages || pages.length === 0) return undefined;
  if (pages.length === 1) return pages[0];
  const first = pages[0];
  const last = pages[pages.length - 1];
  const dirs: DirListDir[] = [];
  const files: DirListFile[] = [];
  const seenDirs = new Set<string>();
  const seenFiles = new Set<string>();
  for (const page of pages) {
    for (const d of page.dirs) {
      if (seenDirs.has(d.path)) continue;
      seenDirs.add(d.path);
      dirs.push(d);
    }
    for (const f of page.files) {
      if (seenFiles.has(f.path)) continue;
      seenFiles.add(f.path);
      files.push(f);
    }
  }
  return {
    prefix: first.prefix,
    dir_count: first.dir_count,
    file_count: first.file_count,
    system_count: first.system_count,
    has_system: first.has_system || (first.system_count ?? 0) > 0,
    dirs,
    files,
    has_more: last.has_more,
    next_cursor: last.next_cursor,
  };
}

function cmpRecent(
  a: { path: string; time?: string; dir: boolean },
  b: { path: string; time?: string; dir: boolean },
): number {
  const dt = tsOf(b.time) - tsOf(a.time);
  if (dt !== 0) return dt;
  if (a.dir !== b.dir) return a.dir ? -1 : 1;
  return asciiLowerCmp(a.path, b.path);
}

export function buildDirRows(opts: {
  dirPages: Map<string, DirPage>;
  sysDirPages?: Map<string, DirPage>;
  previewPrefixes?: ReadonlySet<string>;
  ancestorEntries?: ReadonlyMap<string, DirListDir>;
  summary?: SummaryResult;
  expanded: Set<string>;
  order?: TreeOrder;
  keep?: string;
  keepEntry?: DirListFile | DirListDir;
  keepIsDir?: boolean;
}): TreeRow[] {
  const {
    dirPages,
    sysDirPages,
    previewPrefixes,
    ancestorEntries,
    summary,
    expanded,
    order = "name",
    keep = "",
    keepEntry,
    keepIsDir,
  } = opts;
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
    let injectedNormal = false;

    const syntheticDirMeta = (dirPath: string): { item_count: number; time?: string } => {
      const ae = ancestorEntries?.get(dirPath);
      const sub = dirPages.get(dirPath + "/");
      return {
        item_count: ae?.item_count ?? (sub ? sub.dir_count + sub.file_count : 0),
        time: ae?.time ?? (dirPath === keep ? keepEntry?.time : undefined),
      };
    };

    // Ensure a deep-linked `keep` item (or its ancestors) stays reachable in the tree.
    let keepSysSeg: { seg: string; path: string; isDir: boolean } | null = null;
    if (keep && keep.startsWith(prefix)) {
      const tail = keep.slice(prefix.length);
      const slash = tail.indexOf("/");
      if (slash >= 0) {
        const seg = tail.slice(0, slash);
        const childPath = prefix + seg;
        if (isSystemName(seg)) {
          keepSysSeg = { seg, path: childPath, isDir: true };
        } else if (!dirs.some((d) => d.path === childPath)) {
          const meta = syntheticDirMeta(childPath);
          dirs.push({ name: seg, path: childPath, item_count: meta.item_count, time: meta.time });
          injectedNormal = true;
        }
      } else if (tail) {
        if (isSystemName(tail)) {
          keepSysSeg = { seg: tail, path: keep, isDir: !!keepIsDir };
        } else if (keepIsDir) {
          if (!dirs.some((d) => d.path === keep)) {
            const meta = syntheticDirMeta(keep);
            dirs.push({ name: tail, path: keep, item_count: meta.item_count, time: meta.time });
            injectedNormal = true;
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
            injectedNormal = true;
          }
        }
      }
    }

    const isPreview = !!previewPrefixes?.has(prefix);
    if (order === "recent") {
      // Nested previews keep newest items regardless; sort everything together in recent order.
      const mixed = [
        ...dirs.map((d) => ({ ...d, dir: true as const })),
        ...files.map((f) => ({ ...f, dir: false as const })),
      ].sort(cmpRecent);
      for (const item of mixed) emitNode(item, depth);
    } else {
      const sortedDirs =
        isPreview || injectedNormal ? dirs.slice().sort((a, b) => asciiLowerCmp(a.name, b.name)) : dirs;
      const sortedFiles =
        isPreview || injectedNormal ? files.slice().sort((a, b) => asciiLowerCmp(a.name, b.name)) : files;
      for (const d of sortedDirs) emitNode({ ...d, dir: true }, depth);
      for (const f of sortedFiles) emitNode({ ...f, dir: false }, depth);
    }

    const shownNormal = dirs.length + files.length;
    const totalNormal = page.dir_count + page.file_count;
    const remaining = totalNormal - shownNormal;
    if (page.has_more && remaining > 0) {
      out.push({
        kind: "more",
        parent: parentNoSlash,
        prefix,
        depth,
        remaining,
      });
    }

    const sysCountHint = page.system_count;
    const sysPage = sysDirPages?.get(prefix);
    const sysDirs = (sysPage ? sysPage.dirs : page.dirs).filter((d) => isSystemName(d.name));
    const sysFiles = (sysPage ? sysPage.files : page.files).filter((f) => isSystemName(f.name));
    if (page.has_system || (sysCountHint ?? 0) > 0 || sysDirs.length > 0 || sysFiles.length > 0 || keepSysSeg) {
      const key = systemKey(parentNoSlash);
      const open = expanded.has(key);

      if (keepSysSeg) {
        if (keepSysSeg.isDir) {
          if (!sysDirs.some((d) => d.path === keepSysSeg!.path)) {
            const meta = syntheticDirMeta(keepSysSeg.path);
            sysDirs.push({ name: keepSysSeg.seg, path: keepSysSeg.path, item_count: meta.item_count, time: meta.time });
          }
        } else if (!sysFiles.some((f) => f.path === keepSysSeg!.path)) {
          const c = parseConflict(keepSysSeg.path);
          const origInSys = c && sysFiles.some((f) => f.path === c.original);
          if (!origInSys) {
            const fe = keepEntry as DirListFile | undefined;
            sysFiles.push({
              name: keepSysSeg.seg,
              path: keepSysSeg.path,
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

      const shownSys = sysDirs.length + sysFiles.length;
      const count = sysPage
        ? sysPage.has_more
          ? Math.max(shownSys, sysPage.system_count ?? sysPage.dir_count + sysPage.file_count)
          : shownSys
        : sysCountHint;

      out.push({ kind: "system", parent: parentNoSlash, prefix, depth, count, open });
      if (open && sysPage) {
        if (order === "recent") {
          const mixed = [
            ...sysDirs.map((d) => ({ ...d, dir: true as const })),
            ...sysFiles.map((f) => ({ ...f, dir: false as const })),
          ].sort(cmpRecent);
          for (const item of mixed) emitNode(item, depth + 1);
        } else {
          for (const d of sysDirs.slice().sort((a, b) => asciiLowerCmp(a.name, b.name))) {
            emitNode({ ...d, dir: true }, depth + 1);
          }
          for (const f of sysFiles.slice().sort((a, b) => asciiLowerCmp(a.name, b.name))) {
            emitNode({ ...f, dir: false }, depth + 1);
          }
        }
        const sysTotal = sysPage.system_count ?? sysPage.dir_count + sysPage.file_count;
        const sysRemaining = sysTotal - shownSys;
        if (sysPage.has_more && sysRemaining > 0) {
          out.push({
            kind: "more",
            parent: parentNoSlash,
            prefix,
            depth: depth + 1,
            remaining: sysRemaining,
            includeSystem: true,
          });
        }
      }
    }
  };

  level("", 0);
  return out;
}
