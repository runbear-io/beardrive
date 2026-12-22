import { useEffect, useMemo, useRef, useState } from "react";
import { useVirtualizer } from "@tanstack/react-virtual";
import type { DirListDir, DirListFile, DirPage, SummaryResult } from "../api/types";
import { Icon, closeSidebarOnMobile } from "./shell";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuShortcut,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import {
  ContextMenu,
  ContextMenuContent,
  ContextMenuItem,
  ContextMenuSeparator,
  ContextMenuShortcut,
  ContextMenuTrigger,
} from "@/components/ui/context-menu";
import { buildDirRows, parentOf, systemKey, treeRowKey, type TreeOrder } from "../lib/treeview";
import { registerFilterResults, resetFilterResults, setFilterSel, useSidebarSearch } from "../lib/sidebarSearch";
import { useSearch } from "../hooks/useSearch";
import { requestSearch } from "../search";
import { Marked } from "./Marked";
import { isMac } from "../util";

// The sidebar file tree, virtualized: only the visible window of rows is in
// the DOM (collapsed subtrees aren't rendered at all), so 10k-file projects
// scroll smoothly. The chevron only folds; the row selects (opens a
// folder's listing / a file), except that an open folder's row folds it, and
// the folder whose listing is already showing folds/unfolds, like a plain
// tree. Which rows exist at all —
// conflict copies folded into badges, system files grouped, nested folders
// capped — is lib/treeview.

// Every action the row menu can offer. An absent callback is an action this
// reader cannot take here, and its item is not drawn.
export interface TreeActions {
  open: (path: string) => void;
  newFile?: (folder: string) => void;
  /** Whether a new file may be created in this folder — folder rules can
      make a subtree read-only for someone who may write the project. */
  canCreateIn?: (folder: string) => boolean;
  pinned?: (path: string) => boolean;
  togglePin?: (path: string) => void;
  copyPath: (path: string) => void;
  copyShareLink?: (path: string) => void;
  history?: (path: string) => void;
  insights?: (path: string) => void;
  remove?: (path: string) => void;
  /** Start loading what opening this file will need: on hover, its content;
      on press (`press`), the editor too when this reader can write. */
  prefetch?: (path: string, press: boolean) => void;
}

// The two row menus, ⋯ (a DropdownMenu anchored to its button) and right-click
// (a ContextMenu at the pointer), draw this one list through their own parts.
interface MenuKit {
  Item: typeof DropdownMenuItem | typeof ContextMenuItem;
  Separator: typeof DropdownMenuSeparator | typeof ContextMenuSeparator;
  Shortcut: typeof DropdownMenuShortcut | typeof ContextMenuShortcut;
}
const DROPDOWN_KIT: MenuKit = { Item: DropdownMenuItem, Separator: DropdownMenuSeparator, Shortcut: DropdownMenuShortcut };
const CONTEXT_KIT: MenuKit = { Item: ContextMenuItem, Separator: ContextMenuSeparator, Shortcut: ContextMenuShortcut };

function RowMenuItems({ path, dir, actions, kit }: {
  path: string;
  dir: boolean;
  actions: TreeActions;
  kit: MenuKit;
}) {
  const { Item, Separator, Shortcut } = kit;
  const folder = dir ? path : parentOf(path).replace(/\/$/, "");
  return (
    <>
      <Item onSelect={() => actions.open(path)}>
        <Icon name={dir ? "folderopen" : "doc"} /> {dir ? "Open folder" : "Open"}
        <Shortcut>↵</Shortcut>
      </Item>
      {actions.newFile && (actions.canCreateIn?.(folder) ?? true) && (
        <Item onSelect={() => actions.newFile!(folder)}>
          <Icon name="fileplus" /> New file
        </Item>
      )}
      {actions.togglePin && (
        <Item onSelect={() => actions.togglePin!(path)}>
          <Icon name="star" /> {actions.pinned?.(path) ? "Unpin" : "Pin to sidebar"}
        </Item>
      )}
      <Separator />
      <Item onSelect={() => actions.copyPath(path)}>
        <Icon name="copy" /> Copy path
      </Item>
      {actions.copyShareLink && !dir && (
        <Item onSelect={() => actions.copyShareLink!(path)}>
          <Icon name="link" /> Copy share link
        </Item>
      )}
      {(actions.history || actions.insights) && <Separator />}
      {actions.history && (
        <Item onSelect={() => actions.history!(path)}>
          <Icon name="hist" /> Show history
        </Item>
      )}
      {actions.insights && (
        <Item onSelect={() => actions.insights!(path)}>
          <Icon name="insights" /> View in Insights
        </Item>
      )}
      {actions.remove && !dir && (
        <>
          <Separator />
          <Item variant="destructive" onSelect={() => actions.remove!(path)}>
            <Icon name="trash" /> Delete…
          </Item>
        </>
      )}
    </>
  );
}

// Shift+F10 and the Menu key open the context menu at the focused row, just
// below its label, rather than wherever the browser would place it.
function openContextMenuAt(row: HTMLElement) {
  const r = row.getBoundingClientRect();
  row.dispatchEvent(
    new MouseEvent("contextmenu", { bubbles: true, cancelable: true, clientX: r.left + 24, clientY: r.bottom }),
  );
}

function activateOnKey(fn: () => void) {
  return (e: React.KeyboardEvent) => {
    if (e.key === "Enter" || e.key === " ") {
      e.preventDefault();
      fn();
    }
  };
}

/* Hover and press prefetch for file rows. A hover only counts once the
   pointer rests (~40 ms), so sweeping across a list does not fetch every
   row it crosses; a press starts at once, a click's worth ahead of the
   navigation it is about to cause. */
export function useHoverPrefetch(prefetch?: (path: string, press: boolean) => void) {
  const timer = useRef<ReturnType<typeof setTimeout> | null>(null);
  useEffect(() => () => clearTimeout(timer.current ?? undefined), []);
  return {
    enter: (path: string) => {
      if (!prefetch) return;
      clearTimeout(timer.current ?? undefined);
      timer.current = setTimeout(() => prefetch(path, false), 40);
    },
    leave: () => {
      clearTimeout(timer.current ?? undefined);
      timer.current = null;
    },
    press: (path: string) => {
      if (!prefetch) return;
      clearTimeout(timer.current ?? undefined);
      timer.current = null;
      prefetch(path, true);
    },
  };
}

export function FileTree(props: {
  dirPages: Map<string, DirPage>;
  sysDirPages?: Map<string, DirPage>;
  previewPrefixes?: ReadonlySet<string>;
  ancestorEntries?: ReadonlyMap<string, DirListDir>;
  summary?: SummaryResult;
  expanded: Set<string>;
  onToggle: (path: string) => void;
  currentPath: string;
  listingShowing: boolean; // current view is a folder listing
  /* Prefixes of folders carrying an access rule. The tree is the ONLY place a
     top-level folder appears — the project root renders the connect guide and
     the dashboard, not a listing — so without a mark here a restricted
     top-level folder has nowhere to announce itself. A glyph, not the listing's
     text pill: these rows are 28px and already carry chevron, guides, icon and
     label. */
  restricted: Set<string>;
  /* Desktop: files the hub keeps and this Mac does not, badged like the
     folder listing badges them. */
  absent?: ReadonlySet<string>;
  order?: TreeOrder;
  keepPath?: string;
  keepEntry?: DirListFile | DirListDir;
  keepIsDir?: boolean;
  onLoadMore: (prefix: string, includeSystem?: boolean) => void;
  loadingSlots?: ReadonlySet<string>;
  actions: TreeActions;
}) {
  const {
    dirPages,
    sysDirPages,
    previewPrefixes,
    ancestorEntries,
    summary,
    expanded,
    onToggle,
    currentPath,
    listingShowing,
    restricted,
    absent,
    order,
    keepPath,
    keepEntry,
    keepIsDir,
    onLoadMore,
    loadingSlots,
    actions,
  } = props;
  const scrollRef = useRef<HTMLElement>(null);
  // The row whose ⋯ menu / right-click menu is open, for the row highlight.
  const [menuFor, setMenuFor] = useState<string | null>(null);
  const [contextFor, setContextFor] = useState<string | null>(null);
  const menuScrollTop = useRef(0);
  // A touch long-press opens the context menu, and lifting that finger still
  // fires a click on the same row. The row a touch opened a menu on swallows
  // exactly that one click; a new press, or the menu closing, clears it.
  const pointerType = useRef("");
  const pressOpenedMenu = useRef<string | null>(null);
  const noteMenuOpen = () => {
    menuScrollTop.current = scrollRef.current?.scrollTop ?? 0;
  };
  const hover = useHoverPrefetch(actions.prefetch);

  const resolvedKeep = keepPath ?? currentPath;
  const rows = useMemo(
    () =>
      buildDirRows({
        dirPages,
        sysDirPages,
        previewPrefixes,
        ancestorEntries,
        summary,
        expanded,
        order,
        keep: resolvedKeep,
        keepEntry,
        keepIsDir,
      }),
    [dirPages, sysDirPages, previewPrefixes, ancestorEntries, summary, expanded, order, resolvedKeep, keepEntry, keepIsDir],
  );

  const virtualizer = useVirtualizer({
    count: rows.length,
    getScrollElement: () => scrollRef.current,
    estimateSize: () => (window.matchMedia("(max-width: 768px)").matches ? 44 : 28),
    overscan: 12,
    getItemKey: (i) => treeRowKey(rows[i]),
  });

  // Scroll the selected row into view at most once per currentPath so expanding
  // folders ("Show N more") never yanks scroll back up.
  const lastScrolledPathRef = useRef("");
  useEffect(() => {
    if (!currentPath) {
      lastScrolledPathRef.current = "";
      return;
    }
    if (lastScrolledPathRef.current === currentPath) return;
    const i = rows.findIndex((r) => r.kind === "node" && r.path === currentPath);
    if (i >= 0) {
      lastScrolledPathRef.current = currentPath;
      virtualizer.scrollToIndex(i, { align: "auto" });
    }
  }, [currentPath, rows, virtualizer]);

  const guides = (depth: number) =>
    Array.from({ length: depth }, (_, i) => (
      <span key={i} className="tguide" style={{ left: 8 + i * 13 + 5 }} aria-hidden="true" />
    ));
  const place = (start: number, depth: number) => ({
    position: "absolute" as const,
    top: 0,
    left: 0,
    right: 0,
    transform: `translateY(${start}px)`,
    paddingLeft: 8 + depth * 13,
  });

  return (
    <nav
      id="tree"
      aria-label="Files"
      ref={scrollRef}
      onScroll={(e) => {
        // The virtualizer recycles rows as the tree scrolls, so a menu would
        // be left pointing at a row that is gone or now shows another path.
        // Focus returning to a row nudges the scroll by a few pixels; only a
        // real scroll closes the menu.
        if (!menuFor && !contextFor) return;
        if (Math.abs(e.currentTarget.scrollTop - menuScrollTop.current) < 28) return;
        if (menuFor) setMenuFor(null);
        if (contextFor) document.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", bubbles: true }));
      }}
    >
      <div style={{ height: virtualizer.getTotalSize(), position: "relative" }}>
        {virtualizer.getVirtualItems().map((vi) => {
          const r = rows[vi.index];
          if (r.kind === "more") {
            const loadKey = (r.includeSystem ? "sys:" : "") + r.prefix;
            const loading = !!loadingSlots?.has(loadKey);
            const more = () => {
              if (!loading) onLoadMore(r.prefix, !!r.includeSystem);
            };
            return (
              <div
                key={vi.key}
                className="row tmore"
                role="button"
                tabIndex={0}
                data-more={r.parent}
                data-prefix={r.prefix}
                data-system={r.includeSystem ? "1" : undefined}
                aria-busy={loading || undefined}
                style={place(vi.start, r.depth)}
                onClick={more}
                onKeyDown={activateOnKey(more)}
              >
                {guides(r.depth)}
                <span className="label">
                  {loading ? "Loading…" : r.remaining > 0 ? "Show " + r.remaining + " more" : "Show more"}
                </span>
              </div>
            );
          }
          if (r.kind === "system") {
            const toggle = () => onToggle(systemKey(r.parent));
            return (
              <div
                key={vi.key}
                className={"row dir tsystem" + (r.open ? "" : " collapsed")}
                role="button"
                tabIndex={0}
                aria-expanded={r.open}
                data-system={r.parent}
                style={place(vi.start, r.depth)}
                onClick={toggle}
                onKeyDown={activateOnKey(toggle)}
              >
                {guides(r.depth)}
                <span className="chev">
                  <Icon name="chevd" />
                </span>
                <span className="ticon">
                  <Icon name="system" />
                </span>
                <span className="label">System files</span>
                {r.count !== undefined && <span className="tmeta">{r.count}</span>}
              </div>
            );
          }
          const n = r;
          const { depth, conflicts, fresh } = r;
          const open = n.dir ? expanded.has(n.path) : false;
          const click = () => {
            if (pressOpenedMenu.current === n.path) {
              pressOpenedMenu.current = null;
              return;
            }
            if (n.dir && (open || (currentPath === n.path && listingShowing))) {
              // An open folder folds, like a plain tree; so does a closed one
              // whose listing is already up. Navigating would reveal it again.
              onToggle(n.path);
              return;
            }
            actions.open(n.path);
            if (!n.dir) closeSidebarOnMobile();
          };
          return (
            <ContextMenu
              key={vi.key}
              modal={false}
              onOpenChange={(o) => {
                if (o) {
                  noteMenuOpen();
                  // Radix opens a touch/pen long-press from its own timer,
                  // which may never emit a native contextmenu event.
                  if (pointerType.current && pointerType.current !== "mouse") pressOpenedMenu.current = n.path;
                }
                // Closed without the release click arriving (Escape, a tap
                // elsewhere): nothing is left for the row to swallow.
                else if (pressOpenedMenu.current === n.path) pressOpenedMenu.current = null;
                setContextFor((p) => (o ? n.path : p === n.path ? null : p));
              }}
            >
            <DropdownMenu
              open={menuFor === n.path}
              onOpenChange={(o) => {
                if (o) noteMenuOpen();
                setMenuFor(o ? n.path : null);
              }}
            >
              <ContextMenuTrigger asChild>
                <div
                  className={"row " + (n.dir ? "dir" : "file") + (currentPath === n.path ? " active" : "") + (n.dir && !open ? " collapsed" : "") + (menuFor === n.path || contextFor === n.path ? " menu-open" : "")}
                  data-path={n.path}
                  tabIndex={0}
                  role="button"
                  title={n.name}
                  aria-expanded={n.dir ? open : undefined}
                  style={place(vi.start, depth)}
                  onPointerDown={(e) => {
                    pointerType.current = e.pointerType;
                    pressOpenedMenu.current = null;
                    if (!n.dir) hover.press(n.path);
                  }}
                  onPointerEnter={n.dir ? undefined : () => hover.enter(n.path)}
                  onPointerLeave={n.dir ? undefined : hover.leave}
                  onContextMenu={() => {
                    if (pointerType.current === "touch") pressOpenedMenu.current = n.path;
                  }}
                  onClick={click}
                  onKeyDown={(e) => {
                    if (e.target !== e.currentTarget) return;
                    if ((e.key === "F10" && e.shiftKey) || e.key === "ContextMenu") {
                      e.preventDefault();
                      openContextMenuAt(e.currentTarget);
                      return;
                    }
                    activateOnKey(click)(e);
                  }}
                >
                  {guides(depth)}
                  <span
                    className="chev"
                    onClick={(e) => {
                      if (!n.dir) return;
                      e.stopPropagation();
                      onToggle(n.path);
                    }}
                  >
                    <Icon name="chevd" />
                  </span>
                  <span className="ticon">
                    <Icon name={n.dir ? "folder" : n.link ? "link" : "doc"} />
                  </span>
                  <span className="label" title={n.link ? `${n.name} → ${n.link}` : undefined}>
                    {n.name}
                  </span>
                  {!n.dir && absent?.has(n.path) && <OnHubBadge />}
                  {conflicts > 0 && (
                    <span className="tconflicts">
                      · {conflicts} conflict{conflicts === 1 ? "" : "s"}
                    </span>
                  )}
                  {n.dir && fresh > 0 && (
                <span className="tmeta tnew">
                  {fresh}
                  {summary?.fresh_truncated ? "+" : ""} new
                </span>
              )}
                  {n.dir && restricted.has(n.path) && (
                    <span
                      className="trestricted"
                      role="img"
                      aria-label={n.name + " is a restricted folder"}
                      title="Restricted — not everyone in the workspace has the same access here"
                    >
                      <Icon name="lock" />
                    </span>
                  )}
                  <span className="thover">
                    {n.dir && actions.newFile && (actions.canCreateIn?.(n.path) ?? true) && (
                      <button
                        className="tact"
                        aria-label={"New file in " + n.name}
                        title="New file"
                        tabIndex={-1}
                        onClick={(e) => {
                          e.stopPropagation();
                          actions.newFile!(n.path);
                        }}
                      >
                        <Icon name="plus" />
                      </button>
                    )}
                    <DropdownMenuTrigger asChild>
                      <button
                        className="tact"
                        aria-label={"Actions for " + n.name}
                        title="More actions"
                        tabIndex={-1}
                        onClick={(e) => e.stopPropagation()}
                      >
                        <Icon name="dots" />
                      </button>
                    </DropdownMenuTrigger>
                  </span>
                </div>
              </ContextMenuTrigger>
              <DropdownMenuContent className="row-menu" align="start" onClick={(e) => e.stopPropagation()}>
                <RowMenuItems path={n.path} dir={!!n.dir} actions={actions} kit={DROPDOWN_KIT} />
              </DropdownMenuContent>
            </DropdownMenu>
            <ContextMenuContent className="row-menu" onClick={(e) => e.stopPropagation()}>
              <RowMenuItems path={n.path} dir={!!n.dir} actions={actions} kit={CONTEXT_KIT} />
            </ContextMenuContent>
            </ContextMenu>
          );
        })}
      </div>
    </nav>
  );
}

/* ---- filter mode ----
   Typing in the sidebar search queries /api/p/{id}/search?kind=all&name_only=1:
   folders, then files, each with the folder it lives in underneath so two
   folders with one name are told apart. The last row hands the query to the
   palette, which searches full paths as well as projects and actions. */
const FOLDER_LIMIT = 5;
const FILE_LIMIT = 8;

type TreeFilterHit = {
  dir: boolean;
  name: string;
  path: string;
  ranges: readonly (readonly [number, number])[];
};

export function TreeFilter(props: {
  apiBase: string;
  query: string;
  onOpen: (path: string) => void;
}) {
  const { apiBase, query, onOpen } = props;
  const { sel } = useSidebarSearch();
  const [moreFiles, setMoreFiles] = useState(false);
  const q = query.trim();
  useEffect(() => {
    setMoreFiles(false);
  }, [query]);
  useEffect(() => resetFilterResults, []);

  const searchQ = useSearch({
    scope: "sidebar",
    apiBase,
    query: q,
    buildUrl: (dq) =>
      apiBase +
      "search?q=" +
      encodeURIComponent(dq) +
      "&kind=all&name_only=1&limit_dirs=5&limit_files=100",
    enabled: !!apiBase && !!q,
  });

  const ready = !!searchQ.data && searchQ.data.query === q;
  const settledOrError = ready || searchQ.isError;
  // Keep previous results painted while fetching the next character (no flash to empty).
  const displayData = searchQ.data && !searchQ.isError ? searchQ.data : undefined;
  const folders: TreeFilterHit[] = useMemo(
    () => (displayData ? (displayData.dirs ?? []).map((d) => ({ dir: true, name: d.name, path: d.path, ranges: d.ranges })) : []),
    [displayData],
  );
  const files: TreeFilterHit[] = useMemo(
    () => (displayData ? (displayData.files ?? []).map((f) => ({ dir: false, name: f.name, path: f.path, ranges: f.ranges })) : []),
    [displayData],
  );
  const folderCount = displayData ? (displayData.dir_count ?? folders.length) : 0;
  const fileCount = displayData ? (displayData.file_count ?? files.length) : 0;
  const shownFolders = folders.slice(0, FOLDER_LIMIT);
  const shownFiles = moreFiles ? files : files.slice(0, FILE_LIMIT);
  const flat = [...shownFolders, ...shownFiles];
  const canHighlightMore = ready || searchQ.isError || flat.length > 0;

  useEffect(() => {
    if (!settledOrError) {
      registerFilterResults(flat.length + 1, null, false);
      return;
    }
    if (searchQ.isError) {
      registerFilterResults(1, () => requestSearch(q), true);
      return;
    }
    registerFilterResults(
      flat.length + 1,
      (i) => {
        if (i < flat.length) {
          onOpen(flat[i].path);
          if (!flat[i].dir) closeSidebarOnMobile();
        } else requestSearch(q);
      },
      true,
    );
  });
  const listRef = useRef<HTMLElement>(null);
  useEffect(() => {
    listRef.current?.querySelector(".fhit.sel")?.scrollIntoView({ block: "nearest" });
  }, [sel]);

  const row = (h: TreeFilterHit, i: number) => {
    const parent = parentOf(h.path);
    return (
      <div
        key={(h.dir ? "d:" : "f:") + h.path}
        className={"fhit" + (i === sel ? " sel" : "")}
        role="option"
        aria-selected={i === sel}
        data-path={h.path}
        onMouseEnter={() => setFilterSel(i)}
        onClick={() => {
          onOpen(h.path);
          if (!h.dir) closeSidebarOnMobile();
        }}
      >
        <span className="ticon">
          <Icon name={h.dir ? "folder" : "doc"} />
        </span>
        <span className="fhit-text">
          <Marked className="fhit-name" text={h.name} ranges={h.ranges} offset={parent.length} tag="mark" />
          <span className="fhit-path">{parent || "/"}</span>
        </span>
        {i === sel && <span className="fhit-enter" aria-hidden="true">↵</span>}
      </div>
    );
  };

  return (
    <nav id="tree-filter" aria-label="Matching files" ref={listRef} role="listbox">
      {shownFolders.length > 0 && <div className="fgroup">Folders · {folderCount}</div>}
      {shownFolders.map((h, i) => row(h, i))}
      {shownFiles.length > 0 && <div className="fgroup">Files · {fileCount}</div>}
      {shownFiles.map((h, i) => row(h, shownFolders.length + i))}
      {!moreFiles && files.length > FILE_LIMIT && (
        <button className="fmore" onClick={() => setMoreFiles(true)}>
          Show {files.length - FILE_LIMIT} more files
        </button>
      )}
      {ready && flat.length === 0 && !searchQ.isFetching && <div className="fempty">No file or folder names match</div>}
      {searchQ.isError && <div className="fempty">Could not search right now — press Enter for full search</div>}
      <div
        className={"fhit fcontents" + (canHighlightMore && sel === flat.length ? " sel" : "")}
        role="option"
        aria-selected={canHighlightMore && sel === flat.length}
        onMouseEnter={() => setFilterSel(flat.length)}
        onClick={() => requestSearch(q)}
      >
        <span className="ticon">
          <Icon name="search" />
        </span>
        <span className="fhit-name">More results for “{q}”</span>
        <kbd>{isMac ? "⌘↵" : "Ctrl+↵"}</kbd>
      </div>
    </nav>
  );
}

/* Every ancestor folder of a path (for unfolding the way to it). */
export function ancestorsOf(filePath: string): string[] {
  const parts = filePath.split("/");
  const out: string[] = [];
  let acc = "";
  for (let i = 0; i < parts.length - 1; i++) {
    acc = acc ? acc + "/" + parts[i] : parts[i];
    out.push(acc);
  }
  return out;
}

/* Desktop: a file the hub keeps and this Mac does not (lazy mode). The same
   pill in the folder listing and the tree. */
export function OnHubBadge() {
  return (
    <span className="dl-onhub" aria-label="On hub: kept on the hub, not on this Mac" title="Kept on the hub, not on this Mac. Open downloads it.">
      on hub
    </span>
  );
}
