import type {
  DirListDir,
  DirListFile,
  DirPage,
  ResolveStatResult,
  ResolveTwin,
} from "../api/types.ts";
import { ancestorPrefixesOf, isSystemName, parentOf, systemKey } from "./treeview.ts";

export interface RouteTargetInput {
  path: string;
  view?: string;
  viewTarget?: string;
  version?: string;
  editing?: boolean;
}

export interface CachedDirLookup {
  dir?: DirListDir;
  file?: DirListFile;
}

export type ViewTargetKind = "root" | "dir" | "file" | "missing" | "pending";

export interface TreeTargetState {
  treePath: string;
  keep: string;
  keepIsDir: boolean;
  keepEntry?: DirListFile | DirListDir;
  expandPaths: string[];
  targetKind: ViewTargetKind;
}

export type RouteContentTarget =
  | {
      kind: "none";
      isDir: false;
      isLiveFile: false;
      isFileSurface: false;
      canShare: false;
      provisional: false;
      statLoaded: boolean;
    }
  | {
      kind: "loading";
      isDir: false;
      isLiveFile: false;
      isFileSurface: boolean;
      speculativeFile: boolean;
      canShare: false;
      provisional: true;
      statLoaded: false;
    }
  | {
      kind: "nfc-redirect";
      canonicalPath: string;
      targetKind: "file" | "dir";
      isDir: false;
      isLiveFile: false;
      isFileSurface: false;
      canShare: false;
      provisional: false;
      statLoaded: true;
    }
  | {
      kind: "nfc-ambiguous";
      twins: ResolveTwin[];
      isDir: false;
      isLiveFile: false;
      isFileSurface: false;
      canShare: false;
      provisional: false;
      statLoaded: true;
    }
  | {
      kind: "moved";
      movedTo: string;
      movedKind?: "file" | "folder";
      isDir: false;
      isLiveFile: false;
      isFileSurface: false;
      canShare: false;
      provisional: false;
      statLoaded: true;
    }
  | {
      kind: "missing";
      isDir: false;
      isLiveFile: false;
      isFileSurface: false;
      canShare: false;
      provisional: false;
      statLoaded: true;
    }
  | {
      kind: "dir";
      isDir: true;
      isLiveFile: false;
      isFileSurface: false;
      canShare: true;
      provisional: boolean;
      statLoaded: boolean;
      entry?: DirListDir;
    }
  | {
      kind: "file";
      isDir: false;
      isLiveFile: true;
      isFileSurface: true;
      canShare: true;
      provisional: boolean;
      statLoaded: boolean;
      entry?: DirListFile;
      fileSize?: number;
      conflictCopies: string[];
      originalExists: boolean | undefined;
      symlink?: { target: string; inProject: boolean | undefined };
    }
  | {
      kind: "pinned-version";
      isDir: false;
      isLiveFile: boolean;
      isFileSurface: true;
      recreates: boolean;
      canShare: boolean;
      provisional: boolean;
      statLoaded: boolean;
      entry?: DirListFile;
      fileSize?: number;
      originalExists: undefined;
      symlink: undefined;
    };

export interface ResolvedRouteState {
  content: RouteContentTarget;
  tree: TreeTargetState;
}

const MD_EXT_RE = /\.(?:md|markdown|mdx)$/i;
const TEXT_EXT_RE = /\.(?:txt|json|ya?ml|toml|xml|ini|cfg|conf|sh|zsh|bash|py|ts|tsx|js|jsx|go|rs|java|c|cpp|h|hpp|css|scss|sql|log|env|gitignore|dockerignore)$/i;
const CSV_EXT_RE = /\.(?:csv|tsv)$/i;

export function lookupCachedDirEntry(
  dirPages: ReadonlyMap<string, DirPage>,
  targetPath: string,
): CachedDirLookup | undefined {
  if (!targetPath) return undefined;
  const page = dirPages.get(parentOf(targetPath));
  if (!page) return undefined;
  const dir = page.dirs.find((d) => d.path === targetPath);
  if (dir) return { dir };
  const file = page.files.find((f) => f.path === targetPath);
  if (file) return { file };
  return undefined;
}

// Compute every folder + System files subgroup key needed to reveal `targetPath`.
export function expandPathsForTarget(targetPath: string, targetIsDir: boolean): string[] {
  if (!targetPath) return [];
  const out: string[] = [];
  const segs = targetPath.split("/");
  let acc = "";
  for (let i = 0; i < segs.length; i++) {
    const seg = segs[i];
    const isLast = i === segs.length - 1;
    if (isSystemName(seg)) {
      out.push(systemKey(acc));
    }
    if (!isLast || targetIsDir) {
      acc = acc ? acc + "/" + seg : seg;
      out.push(acc);
    }
  }
  return out;
}

function isSpeculativeTextPath(path: string, route: RouteTargetInput): boolean {
  if (route.editing) return false;
  return !!route.version || MD_EXT_RE.test(path) || TEXT_EXT_RE.test(path) || CSV_EXT_RE.test(path);
}

export function resolveRouteTarget(opts: {
  route: RouteTargetInput;
  stat: ResolveStatResult | undefined;
  statError?: boolean;
  cached?: CachedDirLookup;
  treeCached?: CachedDirLookup;
}): ResolvedRouteState {
  const { route, stat, statError = false, cached, treeCached } = opts;
  const path = route.path;
  const version = !route.view ? route.version : undefined;

  const treePath =
    path ||
    (route.view === "dashboard" || route.view === "history" ? route.viewTarget || "" : "");

  // Resolve view/tree target kind cleanly across files, folders, and scoped views.
  let tree: TreeTargetState;
  if (!treePath) {
    tree = {
      treePath: "",
      keep: "",
      keepIsDir: false,
      expandPaths: [],
      targetKind: "root",
    };
  } else if (stat) {
    if (stat.kind === "dir") {
      tree = {
        treePath,
        keep: treePath,
        keepIsDir: true,
        keepEntry: stat.entry,
        expandPaths: expandPathsForTarget(treePath, true),
        targetKind: "dir",
      };
    } else if (stat.kind === "file" || stat.kind === "symlink") {
      tree = {
        treePath,
        keep: treePath,
        keepIsDir: false,
        keepEntry: stat.entry,
        expandPaths: expandPathsForTarget(treePath, false),
        targetKind: "file",
      };
    } else if (stat.kind === "nfc_redirect" && stat.canonical_path) {
      const isDir = stat.target_kind === "dir";
      tree = {
        treePath,
        keep: "",
        keepIsDir: isDir,
        expandPaths: [],
        targetKind: isDir ? "dir" : "file",
      };
    } else if (stat.kind === "moved") {
      const isDir = stat.moved_kind === "folder";
      tree = {
        treePath,
        keep: "",
        keepIsDir: false,
        expandPaths: [],
        targetKind: isDir ? "dir" : "missing",
      };
    } else {
      // missing or nfc_ambiguous: never pollute tree keep or expanded state.
      tree = {
        treePath,
        keep: "",
        keepIsDir: false,
        expandPaths: [],
        targetKind: "missing",
      };
    }
  } else {
    const fallback = treeCached ?? (treePath === path ? cached : undefined);
    if (fallback?.dir) {
      tree = {
        treePath,
        keep: treePath,
        keepIsDir: true,
        keepEntry: fallback.dir,
        expandPaths: expandPathsForTarget(treePath, true),
        targetKind: "dir",
      };
    } else if (fallback?.file) {
      tree = {
        treePath,
        keep: treePath,
        keepIsDir: false,
        keepEntry: fallback.file,
        expandPaths: expandPathsForTarget(treePath, false),
        targetKind: "file",
      };
    } else {
      tree = {
        treePath,
        keep: "",
        keepIsDir: false,
        expandPaths: [],
        targetKind: statError ? "missing" : "pending",
      };
    }
  }

  // Keep unused import suppressed only if we don't need ancestorPrefixesOf here.
  void ancestorPrefixesOf;

  if (!path || route.view) {
    return {
      content: {
        kind: "none",
        isDir: false,
        isLiveFile: false,
        isFileSurface: false,
        canShare: false,
        provisional: false,
        statLoaded: true,
      },
      tree,
    };
  }

  if (stat) {
    if (stat.kind === "nfc_redirect" && stat.canonical_path) {
      return {
        content: {
          kind: "nfc-redirect",
          canonicalPath: stat.canonical_path,
          targetKind: stat.target_kind ?? "file",
          isDir: false,
          isLiveFile: false,
          isFileSurface: false,
          canShare: false,
          provisional: false,
          statLoaded: true,
        },
        tree,
      };
    }
    if (stat.kind === "nfc_ambiguous" && stat.nfc_twins) {
      return {
        content: {
          kind: "nfc-ambiguous",
          twins: stat.nfc_twins,
          isDir: false,
          isLiveFile: false,
          isFileSurface: false,
          canShare: false,
          provisional: false,
          statLoaded: true,
        },
        tree,
      };
    }
    if (stat.kind === "moved" && stat.moved_to) {
      // A pinned ?v= addresses exact immutable bytes even when the live path moved away.
      if (version) {
        return {
          content: {
            kind: "pinned-version",
            isDir: false,
            isLiveFile: false,
            isFileSurface: true,
            recreates: true,
            canShare: false,
            provisional: false,
            statLoaded: true,
            originalExists: undefined,
            symlink: undefined,
          },
          tree,
        };
      }
      return {
        content: {
          kind: "moved",
          movedTo: stat.moved_to,
          movedKind: stat.moved_kind,
          isDir: false,
          isLiveFile: false,
          isFileSurface: false,
          canShare: false,
          provisional: false,
          statLoaded: true,
        },
        tree,
      };
    }
    if (stat.kind === "missing") {
      if (version) {
        return {
          content: {
            kind: "pinned-version",
            isDir: false,
            isLiveFile: false,
            isFileSurface: true,
            recreates: true,
            canShare: false,
            provisional: false,
            statLoaded: true,
            originalExists: undefined,
            symlink: undefined,
          },
          tree,
        };
      }
      return {
        content: {
          kind: "missing",
          isDir: false,
          isLiveFile: false,
          isFileSurface: false,
          canShare: false,
          provisional: false,
          statLoaded: true,
        },
        tree,
      };
    }
    if (stat.kind === "dir") {
      return {
        content: {
          kind: "dir",
          isDir: true,
          isLiveFile: false,
          isFileSurface: false,
          canShare: true,
          provisional: false,
          statLoaded: true,
          entry: stat.entry as DirListDir | undefined,
        },
        tree,
      };
    }
    const fe = stat.entry as DirListFile | undefined;
    if (version) {
      return {
        content: {
          kind: "pinned-version",
          isDir: false,
          isLiveFile: true,
          isFileSurface: true,
          recreates: false,
          canShare: true,
          provisional: false,
          statLoaded: true,
          entry: fe,
          fileSize: fe?.size,
          originalExists: undefined,
          symlink: undefined,
        },
        tree,
      };
    }
    return {
      content: {
        kind: "file",
        isDir: false,
        isLiveFile: true,
        isFileSurface: true,
        canShare: true,
        provisional: false,
        statLoaded: true,
        entry: fe,
        fileSize: fe?.size,
        conflictCopies: stat.conflict_copies ?? [],
        originalExists: stat.original_exists ?? false,
        symlink:
          stat.kind === "symlink" && fe?.link
            ? { target: fe.link, inProject: !!stat.link_in_project }
            : undefined,
      },
      tree,
    };
  }

  // Stat is still pending: render immediately from cached directory data without blocking.
  if (cached?.dir) {
    return {
      content: {
        kind: "dir",
        isDir: true,
        isLiveFile: false,
        isFileSurface: false,
        canShare: true,
        provisional: true,
        statLoaded: false,
        entry: cached.dir,
      },
      tree,
    };
  }
  if (cached?.file) {
    if (version) {
      return {
        content: {
          kind: "pinned-version",
          isDir: false,
          isLiveFile: true,
          isFileSurface: true,
          recreates: false,
          canShare: true,
          provisional: true,
          statLoaded: false,
          entry: cached.file,
          fileSize: cached.file.size,
          originalExists: undefined,
          symlink: undefined,
        },
        tree,
      };
    }
    return {
      content: {
        kind: "file",
        isDir: false,
        isLiveFile: true,
        isFileSurface: true,
        canShare: true,
        provisional: true,
        statLoaded: false,
        entry: cached.file,
        fileSize: cached.file.size,
        conflictCopies: [],
        // Unknown while stat is pending — banners suppress absent-original / outside-project warnings.
        originalExists: undefined,
        symlink: cached.file.link ? { target: cached.file.link, inProject: undefined } : undefined,
      },
      tree,
    };
  }

  return {
    content: {
      kind: "loading",
      isDir: false,
      isLiveFile: false,
      isFileSurface: isSpeculativeTextPath(path, route),
      speculativeFile: isSpeculativeTextPath(path, route),
      canShare: false,
      provisional: true,
      statLoaded: false,
    },
    tree,
  };
}
