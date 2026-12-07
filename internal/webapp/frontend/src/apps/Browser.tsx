import { useCallback, useEffect, useLayoutEffect, useMemo, useRef, useState, type CSSProperties, type ReactNode } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Button } from "@/components/ui/button";
import { atLeast } from "../api/types";
import { getJSON, postJSON, putText } from "../api/http";
import type { ChangeFileDelta, DirListFile, Project, ResolveStatResult, ServerConfig, UndoPlan } from "../api/types";
import {
  loadMoreDirPage,
  patchBrowseAndRevalidate,
  useDirPage,
  useDirTreeQueries,
  useHeat,
  useHomeInsights,
  useResolveStat,
  useSummary,
} from "../hooks/useBrowse";
import { useProjectEvents } from "../hooks/useProjectEvents";
import { usePresence } from "../hooks/usePresence";
import { PresenceBar } from "../components/PresenceBar";
import { fileURLFor, textQueryOptions, type BlobText } from "../hooks/useBlob";
import { useFolders, useShares } from "../hooks/useHub";
import { ruleFor } from "../lib/folders";
import { urlForPath, urlForView, withoutFull, type Route } from "../router";
import { currentNavType, navigate, useLocationPath } from "../nav";
import { CSV_EXT, HTML_EXT, IMG_EXT, MD_EXT, PDF_EXT, TEXT_EXT, copyText, headingSlug } from "../util";
import { toast } from "../toast";
import { modalConfirm, modalPrompt } from "../modal";
import { onSearchRequest } from "../search";
import { AppShell, Icon, Page, RailBase, Topbar, closeSidebarOnMobile, syncSidebarInert, type PageWidth } from "../components/shell";
import { FileTree, TreeFilter, type TreeActions } from "../components/FileTree";
import { Pinned, PinnedRail } from "../components/Pinned";
import { SidebarSearch } from "../components/ProjectNav";
import { useOpenCommentCounts } from "../hooks/useSidebar";
import { markAllSeen, noteLeaving, pinsOf, setTreeOrder, togglePin, usePins, useTreeOrder, useVisitBaseline } from "../lib/visits";
import { clearFilter, useSidebarSearch } from "../lib/sidebarSearch";
import { ancestorPrefixesOf, type TreeOrder } from "../lib/treeview";
import { Breadcrumbs } from "../components/Breadcrumbs";
import { FolderListing } from "../components/FolderListing";
import { FileSkeleton, FileView, prefetchEditText, prefetchFile, preloadEditorForPath, preloadTextEditor, preloadVisualEditor, renderQuery } from "../components/FileView";
import { ShareDialog } from "../components/ShareDialog";
import { ShareBanner } from "../components/ShareBanner";
import { CommentPanel, CommentSurface } from "../components/Comments";
import { useComments } from "../hooks/useComments";
import { Palette, type PaletteItem } from "../components/Palette";
import { Home } from "../components/Home";
import { liveRecents, noteOpened, useRecents } from "../lib/recents";
import { Insights, useInsightsDevices } from "../components/Insights";
import { HistoryView, historyTitle } from "../components/HistoryView";
import { WidthHandles } from "../components/WidthHandle";
import type { Run } from "../lib/runs";
import { anchorFromHash, armGoal, applyGoal, noteScroll, retarget, type Goal } from "../lib/scroll";
import { VersionBanner } from "../components/VersionBanner";
import { ConflictBanner } from "../components/ConflictBanner";
import { parseConflict } from "../lib/conflict";

// Files the browser editor can only refuse: images (not SVG — that is XML
// text, and its source edits fine), PDFs, archives, media and fonts. Edit
// would open on "this file is not text", so it is not offered.
const NO_EDIT_EXT = /\.(png|jpe?g|gif|webp|ico|bmp|avif|pdf|zip|tar|gz|tgz|7z|rar|mp4|webm|mov|mp3|wav|m4a|ogg|woff2?|ttf|otf|eot)$/i;

// The browsing surface shared by hub projects and single-volume mode: the
// file tree, folder listings, file views, and every topbar action. Sidebar
// chrome (vault header, project nav, org bar) is injected by the caller;
// key this component by project id so tree state resets on project switch.
export default function Browser(props: {
  config: ServerConfig;
  apiBase: string;
  route: Route;
  hub: boolean;
  project?: Project;
  projects?: Project[];
  sidebar: { vault?: ReactNode; projectsNav?: ReactNode; railTop?: ReactNode; railNav?: ReactNode; orgBar?: ReactNode };
  // Admin panels (org admin, hub settings) replace the content pane without
  // touching the URL — matching the classic app, where they were never
  // routes. Any navigation closes them (the caller owns that state).
  panel?: { crumb: string; body: ReactNode } | null;
  onClosePanel?: () => void; // panels are not routes: same-path navigation needs an explicit close
}) {
  const { config, apiBase, route, hub, project } = props;
  // Scroll memo key, one slot per URL — with `full` stripped, because
  // entering and leaving fullscreen is the SAME page. useLocationPath is
  // pathname+search, so without this a ?full=1 push looked like a fresh route
  // and armed a goal of 0: the reader was thrown to the top of the document
  // the moment they asked for more of it.
  const routeKey = withoutFull(useLocationPath());
  const qc = useQueryClient();

  const live = !hub || !!project;
  const pid = hub ? project?.id : undefined;
  const since = useVisitBaseline(pid);
  const pins = usePins(pid);
  const recents = useRecents(pid);
  const treeOrder = useTreeOrder();
  const summaryPaths = useMemo(
    () => [...recents.map((r) => r.path), ...pins],
    [recents, pins],
  );
  const summary = useSummary(apiBase, since, summaryPaths, live);

  // Live updates on top of the queries above: a teammate's change updates
  // what it touched as it happens.
  const { people, setPeople } = usePresence(apiBase, route.path ?? "", live);
  useProjectEvents(apiBase, live, setPeople);
  const heatMap = useHeat(apiBase, hub && !!project && !!config.reads?.enabled);
  // Folder rules, for the badge on a restricted folder's row. Same shape as
  // heatMap: one project-wide query, read from cache by the dialog too.
  const { data: folderData } = useFolders(hub && !!project ? project?.id : undefined);
  const folderRules = useMemo(() => folderData?.folders || [], [folderData]);
  // Slash-terminated prefixes are how the hub stores them; the tree keys on
  // plain paths, so strip it once here rather than per row.
  const restrictedDirs = useMemo(
    () => new Set(folderRules.map((r) => r.prefix.replace(/\/$/, ""))),
    [folderRules],
  );
  // Dashboard data: the per-device breakdown, plus a fresh heat fetch when
  // a dashboard surface opens (the ambient heat cache may be a minute old).
  const isHome = hub && !!project && !route.path && !route.view;
  const insightsOpen = route.view === "dashboard";
  const devices = useInsightsDevices(apiBase, insightsOpen);
  const homeInsights = useHomeInsights(apiBase, isHome && live);
  useEffect(() => {
    if (insightsOpen || isHome) qc.invalidateQueries({ queryKey: ["heat", apiBase] });
  }, [insightsOpen, isHome, apiBase, qc]);

  const path = route.path;
  // ?v= belongs to the file page; a view route or folder ignores it.
  const version = !route.view ? route.version : undefined;
  // On scoped view routes (/dashboard/<p>, /history/<p>) the subject of the
  // page is the target — the tree highlights it, not a menu item.
  const treePath = path || (route.view === "dashboard" || route.view === "history" ? route.viewTarget || "" : "");
  const statQ = useResolveStat(apiBase, treePath, treeOrder, true, live && !!treePath);
  const stat = path ? statQ.data : undefined;
  const statLoaded = !path || stat !== undefined;

  const isDir = !!path && stat?.kind === "dir";
  // A file only counts as one when /resolve?stat=1 confirms it — a missing
  // path gets the not-found view, not a broken file view. A pinned version
  // (?v=) is the exception: it names exact bytes, which outlive the file.
  const isFile =
    !!path &&
    (stat?.kind === "file" ||
      stat?.kind === "symlink" ||
      (!!version && !isDir && stat?.kind !== "nfc_redirect" && stat?.kind !== "nfc_ambiguous"));
  // Allow cold file routes (Markdown, text, CSV, or pinned ?v=) to paint
  // immediately without blocking on /resolve?stat=1; corrected smoothly once stat lands.
  const speculativeFile =
    !statLoaded && !!path && !route.view && !route.editing && (!!version || MD_EXT.test(path) || TEXT_EXT.test(path) || CSV_EXT.test(path));

  const nfcTwin =
    stat?.kind === "nfc_redirect" && stat.canonical_path
      ? { path: stat.canonical_path, kind: stat.target_kind ?? ("file" as const) }
      : undefined;
  const ambiguousNfcTwins = stat?.kind === "nfc_ambiguous" ? stat.nfc_twins : undefined;
  const isMissing = !!path && stat?.kind === "missing" && !version;
  const conflictCopies = stat?.conflict_copies ?? [];
  const originalExists = !!stat?.original_exists;
  const statFileEntry = stat && !isDir ? (stat.entry as DirListFile | undefined) : undefined;
  const fileSymlink =
    stat?.kind === "symlink" && statFileEntry?.link
      ? { target: statFileEntry.link, inProject: !!stat.link_in_project }
      : undefined;
  const fileSize = statFileEntry?.size;

  useEffect(() => {
    if (!nfcTwin) return;
    navigate(
      urlForPath(nfcTwin.path, project?.id, version, route.full, nfcTwin.kind === "file" && route.editing) + window.location.hash,
      { replace: true },
    );
  }, [nfcTwin, project?.id, version, route.full, route.editing]);
  const listingShowing = isDir && !route.view;
  // Home's "Jump back in": the current version of a file, opened in a project.
  useEffect(() => {
    if (hub && project && isFile && !version) noteOpened(project.id, path);
  }, [hub, project, isFile, path, version]);
  // A markdown address does not need /resolve?stat=1 to start fetching its content.
  useEffect(() => {
    if ((!hub || project) && !statLoaded && path && !route.view && MD_EXT.test(path)) qc.prefetchQuery(renderQuery(apiBase, path, version));
  }, [hub, project, statLoaded, path, route.view, version, apiBase, qc]);

  /* ---- an address whose file moved ---- */
  const [movedFrom, setMovedFrom] = useState<{ from: string; to: string } | null>(null);
  useEffect(() => {
    if (!path || stat?.kind !== "moved" || !stat.moved_to) return;
    setMovedFrom({ from: path, to: stat.moved_to });
    navigate(urlForPath(stat.moved_to, project?.id, undefined, route.full, route.editing), {
      replace: true,
    });
  }, [path, stat?.kind, stat?.moved_to, project?.id, route.full, route.editing]);

  /* ---- tree expansion ---- */
  const [expanded, setExpanded] = useState<Set<string>>(() => new Set());
  const dirPrefixes = useMemo(() => {
    const out = [""];
    for (const k of expanded) {
      if (!k.startsWith("\u0000sys:")) out.push(k + "/");
    }
    return out;
  }, [expanded]);
  const sysPrefixes = useMemo(() => {
    const out: string[] = [];
    for (const k of expanded) {
      if (k.startsWith("\u0000sys:")) {
        const parent = k.slice(5);
        out.push(parent ? parent + "/" : "");
      }
    }
    return out;
  }, [expanded]);
  const { dirPages, sysDirPages } = useDirTreeQueries(apiBase, dirPrefixes, sysPrefixes, treeOrder, live);
  const rootDir = dirPages.get("");
  const listingPrefix = isDir ? path + "/" : "";
  const folderListingPage = useDirPage(apiBase, listingPrefix, "name", false, live && isDir);
  const rootListingPage = useDirPage(apiBase, "", "name", false, live && isHome);
  const [loadingMore, setLoadingMore] = useState<Set<string>>(() => new Set());
  const onLoadMore = useCallback(
    async (prefix: string, orderOverride?: TreeOrder, includeSystem = false) => {
      const ord = orderOverride ?? treeOrder;
      const key = (includeSystem ? "sys:" : "") + prefix;
      setLoadingMore((s) => new Set(s).add(key));
      try {
        await loadMoreDirPage(qc, apiBase, prefix, ord, includeSystem);
      } finally {
        setLoadingMore((s) => {
          const next = new Set(s);
          next.delete(key);
          return next;
        });
      }
    },
    [qc, apiBase, treeOrder],
  );
  const firstLoad = useRef(true);
  useEffect(() => {
    // First render of the tree: every folder starts closed, except a lone
    // root folder — opening it spares the user a single shut folder.
    if (!rootDir || !firstLoad.current) return;
    firstLoad.current = false;
    if (rootDir.dir_count === 1 && rootDir.dirs.length === 1) {
      setExpanded((s) => new Set(s).add(rootDir.dirs[0].path));
    }
  }, [rootDir]);
  useEffect(() => {
    // Opening any path (tree click, palette, wikilink, deep link — or a
    // scoped dashboard/history view of it) unfolds the way to it; a selected
    // folder itself opens too.
    if (!treePath) return;
    setExpanded((s) => {
      const next = new Set(s);
      for (const a of ancestorPrefixesOf(treePath)) next.add(a.slice(0, -1));
      if (statQ.data?.kind === "dir") next.add(treePath);
      return next;
    });
  }, [treePath, statQ.data?.kind]);
  const onToggle = useCallback((p: string) => {
    setExpanded((s) => {
      const next = new Set(s);
      if (next.has(p)) next.delete(p);
      else next.add(p);
      return next;
    });
  }, []);

  /* ---- per-route scroll restoration ----
     Back/forward returns the reader to where they were; fresh navigations
     start at the top. Views call onRendered when their content lands (and
     again when async sections grow), and we re-apply the target until it
     fits — until the reader scrolls, which retires the goal for good. The
     state machine itself lives in lib/scroll, where it can be tested. */
  const contentRef = useRef<HTMLElement>(null);
  const memo = useRef(new Map<string, number>());
  const scrollGoal = useRef<Goal>(armGoal("", 0));
  const onRendered = useCallback(() => {
    const c = contentRef.current;
    if (!c) return;
    const g = scrollGoal.current;
    if (g.anchor && g.key === routeKey) {
      const el = findAnchor(c, g.anchor);
      if (!el) {
        // Not rendered yet (or no such heading): hold the page at the goal's
        // base offset without spending an attempt, so the heading still
        // lands when the document does.
        if (g.attempts === 0 && Math.abs(c.scrollTop - g.want) > 2) c.scrollTo({ top: g.want, behavior: "instant" });
        return;
      }
      retarget(g, routeKey, el.getBoundingClientRect().top - c.getBoundingClientRect().top + c.scrollTop);
    }
    const top = applyGoal(g, routeKey);
    // "instant" is load-bearing: #content carries scroll-behavior: smooth
    // (style.css), and an animated restore would fire intermediate scroll
    // events that noteScroll would read as the reader taking over.
    if (top !== null) c.scrollTo({ top, behavior: "instant" });
  }, [routeKey]);
  const onRenderedRef = useRef(onRendered);
  onRenderedRef.current = onRendered;
  const routeKeyRef = useRef(routeKey);
  routeKeyRef.current = routeKey;
  useEffect(() => {
    // A #heading is an explicit destination, including on Back/Forward.
    // Without one, Back/Forward restores the remembered offset.
    const remembered = currentNavType() === "POP" ? memo.current.get(routeKey) : undefined;
    scrollGoal.current = armGoal(
      routeKey,
      remembered ?? 0,
      anchorFromHash(window.location.hash),
    );
    // Apply once right here. Views call onRendered from their own effects,
    // and React runs CHILD effects before the parent's — so this route's
    // onRendered has already fired, against the goal of the route we just
    // LEFT, and was discarded on the key check. Without this the new goal
    // would sit armed and never applied, which is why Back landed at the
    // top instead of the remembered offset. Later onRendered calls still
    // cover content that grows after first paint.
    onRendered();
  }, [routeKey, onRendered]);
  const onScroll = useCallback(() => {
    const c = contentRef.current;
    if (!c) return;
    memo.current.set(routeKey, c.scrollTop);
    noteScroll(scrollGoal.current, routeKey, c.scrollTop, c.scrollHeight - c.clientHeight);
  }, [routeKey]);

  /* A #heading on the page already showing: no route change re-arms the
     goal, so arm it here. Back/Forward between two headings of one file is
     that case too — the address differs only in its hash, which the route
     key does not see. */
  const jumpToAnchor = useCallback((hash: string) => {
    const anchor = anchorFromHash(hash);
    const c = contentRef.current;
    if (!anchor || !c) return;
    scrollGoal.current = armGoal(routeKeyRef.current, c.scrollTop, anchor);
    onRenderedRef.current();
  }, []);
  useEffect(() => {
    const onPop = () => {
      // A different page is the route effect's to arm.
      if (withoutFull(window.location.pathname + window.location.search) !== routeKeyRef.current) return;
      jumpToAnchor(window.location.hash);
    };
    window.addEventListener("popstate", onPop);
    return () => window.removeEventListener("popstate", onPop);
  }, [jumpToAnchor]);

  /* ---- navigation ---- */
  const openPath = useCallback(
    // A version (a history row's content hash) pins the file page to those
    // exact bytes; without one the page is the current file. Fullscreen
    // carries over: it is the reading mode, not a property of one file, and
    // a folder target drops out of it on its own (see `full` below).
    (p: string, v?: string) => {
      navigate(urlForPath(p, project?.id, v, route.full));
      closeSidebarOnMobile();
    },
    [project?.id, route.full],
  );
  // A link out of a rendered document, optionally to one of its headings.
  const openLink = useCallback(
    (p: string, hash?: string) => {
      const before = routeKeyRef.current;
      navigate(urlForPath(p, project?.id, undefined, route.full) + (hash || ""));
      closeSidebarOnMobile();
      if (hash && withoutFull(window.location.pathname + window.location.search) === before) jumpToAnchor(hash);
    },
    [project?.id, route.full, jumpToAnchor],
  );
  const openHistory = useCallback(
    (target: string) => navigate(urlForView("history", project?.id, target)),
    [project?.id],
  );

  /* ---- topbar state + actions ---- */
  const [meta, setMeta] = useState<ReactNode>("");
  const [shareOpen, setShareOpen] = useState(false);
  const [moreOpen, setMoreOpen] = useState(false);
  const [paletteOpen, setPaletteOpen] = useState(false);
  const [paletteQuery, setPaletteQuery] = useState("");
  useEffect(
    () =>
      onSearchRequest((q) => {
        setPaletteQuery(q ?? "");
        setPaletteOpen(true);
      }),
    [],
  );
  const downloadRef = useRef<HTMLAnchorElement>(null);
  const printRef = useRef<HTMLAnchorElement>(null);
  // "Save the open file now", filled by the editor while editing: Done awaits
  // it (briefly) so leaving never strands the last words in a pending save.
  // It answers false when the save is waiting on the user (ShrinkDialog).
  const editFlushRef = useRef<(() => Promise<boolean>) | null>(null);
  // A Done already saving: a second click waits on the first, never leaves
  // past it (that would skip the shrink question its answer may open).
  const leavingFlushRef = useRef<(() => Promise<boolean>) | null>(null);

  const panel = props.panel ?? null;
  // Sharing is a write — a read-only member sees no Share button rather than
  // one that 403s. It now covers FOLDERS too: the dialog is where a folder's
  // access is set, and "shares are per-file" was only ever true of public
  // links, which the dialog says in its own words. On desktop project.perm
  // carries the hub's answer for this account (HubApp resolves it from the
  // proxied /permissions), so this same gate is accurate there too.
  const canShare = !panel && hub && !!project && (isFile || isDir) && atLeast(project.perm, "write");

  // Editing needs write, a real file, and the CURRENT version: editing a
  // pinned ?v= would journal a new put built on an old body, silently
  // discarding whatever happened since. Read-only members get no button
  // rather than a button that 403s — the same rule Share follows.
  // Editing is gated per FOLDER, not just per project: upload/content now
  // runs writablePath server-side, so a project-level check alone would show
  // an Edit button on a read-only folder that 403s on the first save — the
  // "button that 403s" Share deliberately avoids. FolderRule.me is the hub's
  // own answer for this account, so this reads its decision rather than
  // recomputing one.
  const folderPerm = (p: string): string | undefined =>
    ruleFor(folderRules, p)?.me;
  const canEdit =
    !panel &&
    isFile &&
    !version &&
    (!hub ||
      (!!project &&
        atLeast(folderPerm(path) ?? project.perm, "write")));
  // Edit mode is the URL (/<project-id>/edit/<path>), not component state.
  //
  // That is what makes it shareable: everyone editing one file is in the same
  // co-editing room, so pasting this URL to a teammate drops them into the
  // session rather than onto a read-only page they then have to find the Edit
  // button on. It also buys the things a URL always buys — reload stays in
  // the editor, Back leaves it, and the tab title says Editing.
  //
  // Leaving the file or pinning a version leaves edit mode with it, the same
  // as before: openPath builds a plain file URL, and canEdit is false for a
  // ?v= version, so the editor never opens on bytes it would overwrite.
  const editing = !!route.editing && canEdit;
  // Someone who can edit what they are reading may well press Edit, and the
  // editor is a separate download: fetch it once the page has settled — at
  // once when the page IS the editor. Only the chunk this file edits with.
  useEffect(() => {
    if (!canEdit || !isFile) return;
    if (editing) {
      preloadEditorForPath(path);
      return;
    }
    const idle = window.requestIdleCallback ?? ((cb: () => void) => window.setTimeout(cb, 1500));
    idle(() => preloadEditorForPath(path));
  }, [canEdit, isFile, editing, path]);
  // HTML edits as its rendered page by default; this is the way down to its
  // markup. Only meaningful for HTML — every other type has one surface.
  const [editSource, setEditSource] = useState(false);
  // Back to the rendered page whenever the editor closes or the file changes,
  // so the next Edit on an HTML file opens where Edit always opens.
  useEffect(() => {
    if (!editing) setEditSource(false);
  }, [editing]);
  useEffect(() => {
    setEditSource(false);
  }, [path, version]);
  // The label and colour on this account's caret in a co-editor's window. The
  // colour is derived from the identity rather than assigned by the server, so
  // the same person is the same colour on everyone's screen and in every
  // session — an index would re-colour the room whenever someone left.
  const editorIdentity = useMemo(() => {
    const who = config.me?.name || config.me?.email || "Someone";
    let h = 0;
    for (let i = 0; i < who.length; i++) h = (h * 31 + who.charCodeAt(i)) % 360;
    return { name: who, colour: `hsl(${h} 70% 45%)` };
  }, [config.me?.name, config.me?.email]);

  /* ---- review comments ----
     Read access is enough to comment (comments.go), so the gate is only
     "a hub that keeps them, on the current version of a file being read".
     Not on a pinned ?v=: a comment there would quote bytes the file no
     longer has. Not while editing: the editor owns selection then. */
  const commentsOn = !panel && hub && !!project && !!config.comments && (isFile || speculativeFile) && !version && !route.editing;
  const { data: threads } = useComments(apiBase, path, commentsOn);
  const fileThreads = useMemo(() => threads || [], [threads]);
  const openThreads = fileThreads.filter((t) => !t.resolved).length;
  const [commentsOpen, setCommentsOpen] = useState(false);
  const [commentFocus, setCommentFocus] = useState<string | null>(null);
  const [picking, setPicking] = useState(false);
  const openComments = useCallback(() => setCommentsOpen(true), []);
  useEffect(() => {
    setCommentFocus(null);
    setPicking(false);
  }, [path]);
  // The link `bdrive comments` prints lands on the thread.
  useEffect(() => {
    if (route.comment) {
      setCommentsOpen(true);
      setCommentFocus(route.comment);
    }
  }, [route.comment]);

  /* ---- fullscreen (?full=1) ----
     The same file page with the app chrome hidden. The flag is derived from
     the URL rather than held in state, so a pasted link lands fullscreen and
     browser Back leaves it like any other navigation.

     `!isDir` rather than `isFile`: isFile waits for the tree to load, so a
     direct hit on /<pid>/<file>?full=1 would paint the whole app for a frame
     before the chrome vanished. A path is a file until the tree says
     otherwise, and a folder carrying ?full=1 simply drops back out. */
  const full = !!route.full && !route.view && !!path && !isDir && !panel;
  // The reading column's dragged width (WidthHandles). Kept here, above the
  // file view, so it holds while the reader moves between files and in and
  // out of fullscreen; null is the default measure. Not persisted — a reload
  // is the reset.
  const [readWidth, setReadWidth] = useState<number | null>(null);
  const fullBtnRef = useRef<HTMLButtonElement>(null);
  const exitRef = useRef<HTMLButtonElement>(null);
  // Whether WE pushed the fullscreen entry. Exit then goes back, collapsing
  // that entry instead of stacking a third; a pasted ?full=1 URL has nothing
  // to pop, so it is replaced in place.
  const pushedFull = useRef(false);
  useEffect(() => {
    pushedFull.current = false;
  }, [path]);
  const enterFull = useCallback(() => {
    pushedFull.current = true;
    // Editing survives the toggle: fullscreen is chrome, and dropping someone
    // out of a live document to give them more room to read it is not what
    // the button says.
    navigate(urlForPath(path, project?.id, version, true, route.editing));
  }, [path, project?.id, version, route.editing]);
  const exitFull = useCallback(() => {
    if (pushedFull.current) {
      pushedFull.current = false;
      history.back();
    } else {
      navigate(urlForPath(path, project?.id, version, false, route.editing), { replace: true });
    }
  }, [path, project?.id, version, route.editing]);
  // Hide the chrome; never unmount it. #content stays the same element, so it
  // keeps its scrollTop across the toggle and the reader does not move — and
  // display:none takes the hidden controls out of the tab order and the
  // accessibility tree together, which is the lesson syncSidebarInert already
  // encodes. useLayoutEffect, not useEffect: a paint between the two is the
  // flash of normal layout a pasted link must not have.
  useLayoutEffect(() => {
    if (!full) return;
    document.body.classList.add("full-view");
    // Otherwise the mobile drawer and its scrim sit over a file that just
    // asked for the whole window.
    document.body.classList.remove("sb-open");
    syncSidebarInert();
    return () => {
      document.body.classList.remove("full-view");
      syncSidebarInert();
    };
  }, [full]);
  // Esc is the other exit — and it can never reach us while focus is inside
  // the HTML sandbox (opaque origin) or the browser's own PDF viewer, which
  // is why the Exit button is painted over both and is not a hover reveal.
  useEffect(() => {
    if (!full) return;
    const onKey = (e: KeyboardEvent) => {
      // The palette owns Escape while it is open, like every other overlay.
      if (e.key !== "Escape" || paletteOpen) return;
      // Already handled: CodeMirror closing its completion list, a menu
      // closing itself. One Escape is one dismissal, never two.
      if (e.defaultPrevented) return;
      // An overlay still on screen owns the key even if it did not claim it
      // (a completion tooltip, a dialog or confirm on top of the page).
      if (document.querySelector('.cm-tooltip-autocomplete, [role="dialog"], [role="alertdialog"], [aria-modal="true"]')) return;
      exitFull();
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, [full, paletteOpen, exitFull]);
  // Focus follows the chrome: onto Exit when it appears, back onto the
  // trigger when it goes. The layout effect above has already removed the
  // body class by then — a display:none button cannot take focus.
  const wasFull = useRef(false);
  useEffect(() => {
    if (full) exitRef.current?.focus();
    else if (wasFull.current) fullBtnRef.current?.focus();
    wasFull.current = full;
  }, [full]);
  // The project's live public links, filtered to the open file. One query
  // for the whole project (Settings reads the same cache entry), so opening
  // a file costs no extra request.
  const { data: shares } = useShares(project?.id, hub && !!project);
  const refreshShares = useCallback(
    () => void qc.invalidateQueries({ queryKey: ["shares", project?.id] }),
    [qc, project?.id],
  );
  const fileShares = isFile ? (shares || []).filter((s) => s.path === path) : [];
  // Desktop only: each mount's hub base URL, for "Copy web link". Hub and
  // desktop use identical route paths (projects are keyed by hub id), so the
  // teammate-shareable URL is just the hub origin + the current pathname.
  const { data: desktopStatus } = useQuery({
    queryKey: ["desktop-status"],
    queryFn: () => getJSON<{ mounts: { project: string; server: string }[] }>("/api/desktop/status"),
    enabled: !!config.desktop,
    staleTime: 60_000,
  });
  const webBase = config.desktop && project ? desktopStatus?.mounts.find((m) => m.project === project.id)?.server : undefined;
  const copyWebLink = useCallback(async () => {
    if (!webBase) return;
    const url = webBase + window.location.pathname;
    const copied = await copyText(url);
    toast(copied ? "Web link copied" : url, !copied);
  }, [webBase]);
  const canHistory = !panel && hub && !!project;
  // Fullscreen is a file-page control: a folder listing and the view routes
  // have no content the chrome is in the way of.
  const canFull = !panel && isFile && !route.view;
  // Browser upload is deliberately absent (for now): content enters through
  // local sync only; the web app is a read/share/history surface.
  const canDownload = !panel && isFile;
  // Stated as exclusions rather than an allowlist, so a file with no
  // extension or an unknown one — the sniffed-as-text case the viewer
  // already renders as text — still offers Copy. Images, PDFs and the HTML
  // iframe are the three things a clipboard cannot usefully hold.
  const canCopy = canDownload && !IMG_EXT.test(path) && !PDF_EXT.test(path) && !HTML_EXT.test(path);
  // PDFs are the one file the app shows that already carries its own print
  // button — the browser's embedded viewer draws one right there in the
  // frame — so a second one in our menu would be the redundant affordance.
  // Not while editing either: CodeMirror only puts the VISIBLE lines in the
  // DOM, so printing an open editor would silently drop most of a long file.
  // Reading is the mode you print from; Done is one click away.
  const canPrint = canDownload && !PDF_EXT.test(path) && !editing;
  const canMore = !panel && (isFile || (hub && !!project && isDir));
  // Downloading while a version is open gives you THAT version — the ⋯ menu
  // offering the current bytes under a page framed as historical was half of
  // what made old versions unreachable.
  const downloadURL = version
    ? apiBase + "blob?sha=" + version + "&name=" + encodeURIComponent(path) + "&download=1"
    : apiBase + "download?path=" + encodeURIComponent(path);

  /* Printing splits by where the document actually lives.
     Everything the app renders into its OWN dom — markdown, text, csv, code,
     images — prints from this page: `@media print` (style.css) drops the
     chrome and hands #content's overflow back to the page, which is the
     issue's "content only".
     Synced HTML cannot. It renders in a sandboxed cross-origin frame, and a
     cross-origin frame prints CLIPPED to its box: the parent may not measure
     the content to size the frame, and an over-tall guess prints the slack as
     blank pages. So HTML opens as a top-level print view that presses Print
     itself (server.go's printView) — the browser's own pagination, not ours.
     `?v=` rides along, so printing a pinned version prints that version.
     Through an anchor rather than window.open, for rel=noopener: the print
     view is opaque-origin but still gets a WindowProxy, and `opener.location`
     is a tab this page owns. */
  const printsInPlace = !HTML_EXT.test(path);
  const printURL = fileURLFor(apiBase, path, version) + "&print=1";
  const printNow = useCallback(() => {
    setMoreOpen(false);
    if (printsInPlace) window.print();
    else printRef.current?.click();
  }, [printsInPlace]);

  // Copy is Download's counterpart: the same bytes, to the clipboard instead
  // of to disk — whole file, frontmatter included, so what you paste back is
  // the file. Through the shared ["text", url] query, so a file already on
  // screen copies without a second request (every reader stores the same
  // BlobText under that key now).
  const copyNow = useCallback(async () => {
    try {
      const data = await qc.fetchQuery(textQueryOptions(fileURLFor(apiBase, path, version), !!version));
      if (data.kind !== "text")
        return toast(
          data.kind === "too-large" ? "Too large to copy — use Download." : "That file isn't text — use Download.",
          true,
        );
      // copyText returns false instead of throwing (util.ts), so branching on
      // it is the whole difference between a failure toast and a success
      // message over an empty clipboard on every http:// self-host.
      const ok = await copyText(data.text);
      toast(ok ? "Copied " + path : "Copy failed — the clipboard needs a secure (https) origin.", !ok);
    } catch (err) {
      toast("Copy failed: " + (err as Error).message, true);
    }
  }, [apiBase, path, version, qc]);

  /* Opening the dialog IS the action now. The mint, its 409 credential gate
     and track("share_created") moved into ShareDialog: the gate used to be a
     modalConfirm, and modal.tsx holds one modal at a time, so it could not
     have stayed out here once a dialog was already open. */
  const shareNow = useCallback(() => setShareOpen(true), []);

  /* ---- restore ----
     Putting an old version back is a write, so a read-only member sees no
     Restore button rather than one that 403s. The restore itself is a new
     change: the tree, the file, and the history feed all move — so it asks
     first, like every other action here that leaves the browser (BEA-129).
     The second line distinguishes replacing the current content from
     recreating a deleted file. Both leave the earlier versions in History.
     Non-danger styling on purpose: restore adds content, it takes none away. */
  const [restoring, setRestoring] = useState("");
  // On desktop project.perm already carries the hub's answer (HubApp resolves
  // it from the proxied /permissions), so no desktop exception is needed here.
  const canRestore = hub && !!project && atLeast(project?.perm, "write");
  const onRestore = useCallback(
    async (p: string, sha: string, recreates: boolean): Promise<boolean> => {
      if (
        !(await modalConfirm(
          "Restore this version of " + p + "?",
          "It syncs to every device as a new change. " +
            (recreates
              ? "The file comes back on every device, and History records the restore like any other change."
              : "You can restore any other version afterwards."),
          "Restore",
        ))
      )
        return false;
      setRestoring(p + sha);
      try {
        await postJSON(apiBase + "restore", { path: p, sha });
        qc.invalidateQueries({ queryKey: ["history", apiBase] });
        qc.invalidateQueries({ queryKey: ["history-summary", apiBase] });
        qc.invalidateQueries({ queryKey: ["homeHistory", apiBase] });
        await patchBrowseAndRevalidate(qc, apiBase, [{ path: p, op: "put", sha, time: new Date().toISOString() }]);
        // Reset, not just invalidated: an invalidated query keeps painting
        // its old data while it refetches, which showed the overwritten
        // version for a moment on opening the file after a restore.
        void qc.resetQueries({ queryKey: ["render", apiBase, p] });
        void qc.resetQueries({ queryKey: ["text", fileURLFor(apiBase, p)] });
        toast("Restored " + p + " — it syncs to every device like any other change.");
        return true;
      } catch (err) {
        toast("Restore failed: " + (err as Error).message, true);
        return false;
      } finally {
        setRestoring("");
      }
    },
    [apiBase, qc],
  );

  /* ---- undo a file a run created ----
     The other half of restore: it takes a file away, on every synced device,
     so it always asks first. History keeps it — the DELETED row it leaves
     restores it back — which is what the confirm says. */
  const [removing, setRemoving] = useState("");
  const onRemove = useCallback(
    async (p: string) => {
      if (
        !(await modalConfirm(
          "Remove " + p + "?",
          "It disappears from every synced device. History keeps it — you can restore it from the DELETED row afterwards.",
          "Remove file",
          true,
        ))
      )
        return;
      setRemoving(p);
      try {
        await postJSON(apiBase + "remove", { path: p });
        qc.invalidateQueries({ queryKey: ["history", apiBase] });
        qc.invalidateQueries({ queryKey: ["history-summary", apiBase] });
        qc.invalidateQueries({ queryKey: ["homeHistory", apiBase] });
        await patchBrowseAndRevalidate(qc, apiBase, [{ path: p, op: "delete" }]);
        qc.invalidateQueries({ queryKey: ["render", apiBase, p] });
        qc.invalidateQueries({ queryKey: ["text", fileURLFor(apiBase, p)] });
        toast("Removed " + p + " — it syncs to every device like any other change.");
      } catch (err) {
        toast("Remove failed: " + (err as Error).message, true);
      } finally {
        setRemoving("");
      }
    },
    [apiBase, qc],
  );

  /* ---- undo a whole agent run ----
     The run-wide form of the two above, and the reason the feed groups runs
     at all: reverting a bad run used to mean clicking file by file and hoping
     you got them all.

     Two calls, both to the same endpoint. The first (`preview: true`) writes
     nothing and asks the SERVER which paths the run touched and what would
     happen to each — the loaded window is paged and filterable, so a list
     computed from what is on screen is wrong exactly when the run is old or
     filtered. The second does it, recomputing the plan server-side rather
     than trusting the one the dialog showed; an op that lands between the two
     makes the confirm one op stale, never the write wrong.

     The warning block is the one thing here that can burn someone: a path a
     teammate changed AFTER the run is reverted too. That is the model
     (last-writer-wins, and per-row restore already behaves this way), so the
     dialog says it out loud instead of the undo being a surprise. */
  const [undoingRun, setUndoingRun] = useState("");
  const onUndoRun = useCallback(
    async (run: Run) => {
      const id = run.session || run.note;
      const sel = run.session
        ? { session: run.session, device: run.entries[0]?.device?.id }
        : { note: run.note, device: run.entries[0]?.device?.id };
      setUndoingRun(id);
      try {
        const plan = await postJSON<UndoPlan>(apiBase + "undo-run", { ...sel, preview: true });
        const after = new Set(plan.changed_after);
        if (!plan.undone.length) {
          toast("Nothing to undo — every file this run touched already holds its pre-run content.");
          return;
        }
        const ok = await modalConfirm(
          "Undo this run?",
          <>
            <div>
              {run.note || id} — {plan.undone.length} file
              {plan.undone.length === 1 ? "" : "s"}
            </div>
            <div className="undo-list">
              {plan.undone.map((a) => (
                <div className="undo-row" key={a.path}>
                  <span className="undo-path">{a.path}</span>
                  {after.has(a.path) && <span className="undo-after">changed after this run</span>}
                  <span className="undo-what">
                    {a.action === "remove" ? "remove (the run created it)" : "restore to pre-run version"}
                  </span>
                </div>
              ))}
            </div>
            {after.size > 0 && (
              <div className="undo-warn">
                {after.size} file{after.size === 1 ? " was" : "s were"} changed by someone else after
                this run. Undoing overwrites {after.size === 1 ? "that change" : "those changes"} too.
              </div>
            )}
            {plan.skipped.length > 0 && (
              <div>
                {plan.skipped.length} already hold{plan.skipped.length === 1 ? "s" : ""} its pre-run
                content and will be left alone.
              </div>
            )}
            {/* Never silently drop a category: a path the hub's own upload
                door refuses is left out of the undo, and a dialog that
                listed only what it WILL do would read as "all of it". */}
            {plan.refused.length > 0 && (
              <div>
                {plan.refused.length} path{plan.refused.length === 1 ? "" : "s"} can't be written by
                the hub and will be left alone: {plan.refused.join(", ")}.
              </div>
            )}
          </>,
          "Undo run",
          true,
        );
        if (!ok) return;
        const done = await postJSON<UndoPlan>(apiBase + "undo-run", sel);
        qc.invalidateQueries({ queryKey: ["history", apiBase] });
        qc.invalidateQueries({ queryKey: ["history-summary", apiBase] });
        qc.invalidateQueries({ queryKey: ["homeHistory", apiBase] });
        const nowIso = new Date().toISOString();
        const deltas: ChangeFileDelta[] =
          done.undone.length <= 16
            ? done.undone.map((a) =>
                a.action === "remove" ? { path: a.path, op: "delete" } : { path: a.path, op: "put", time: nowIso },
              )
            : [];
        await patchBrowseAndRevalidate(qc, apiBase, deltas);
        for (const a of done.undone) {
          qc.invalidateQueries({ queryKey: ["render", apiBase, a.path] });
          qc.invalidateQueries({ queryKey: ["text", fileURLFor(apiBase, a.path)] });
        }
        const skipped = done.skipped.length ? `, skipped ${done.skipped.length} (already current)` : "";
        toast(`Undid ${done.undone.length} file${done.undone.length === 1 ? "" : "s"}${skipped}.`);
      } catch (err) {
        toast("Undo failed: " + (err as Error).message, true);
      } finally {
        setUndoingRun("");
      }
    },
    [apiBase, qc],
  );

  const historyNow = useCallback(() => {
    if (!path) return openHistory("");
    openHistory(isDir ? path + "/" : path);
  }, [path, isDir, openHistory]);

  /* ---- ⌘K palette ---- */
  useEffect(() => {
    const onKey = (e: KeyboardEvent) => {
      if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === "k") {
        e.preventDefault();
        setPaletteQuery("");
        setPaletteOpen((v) => !v);
      }
    };
    window.addEventListener("keydown", onKey);
    return () => window.removeEventListener("keydown", onKey);
  }, []);

  const paletteCandidates = useCallback((): PaletteItem[] => {
    const items: PaletteItem[] = [];
    const add = (item: PaletteItem) => items.push(item);
    // The project's own pages, first and unconditional: on a path that
    // doesn't resolve the tree-derived entries are gone and the switcher lists
    // only OTHER projects, so without these the palette — the natural escape
    // hatch on a dead route — is the one surface with no way back (BEA-52).
    // Panels aren't routes and only close on a location CHANGE, so picking the
    // page you're already on needs the explicit close.
    if (hub && project) {
      const pid = project.id;
      const go = (to: string) => () => {
        props.onClosePanel?.();
        navigate(to);
      };
      // Home is labelled with the project's name, so typing the name of the
      // project you are IN finds it: the switcher below rightly leaves the
      // current project out (BEA-105). Same order as the sidebar.
      add({ icon: "home", label: project.name, hint: "Home", kind: "project", group: "Go to", run: go("/" + pid) });
      const page = (icon: string, label: string, to: string) =>
        add({ icon, label, kind: "page", group: "Go to", run: go(to) });
      page("activity", "Activity", urlForView("history", pid));
      page("insights", "Insights", urlForView("dashboard", pid));
      page("gear", "Settings", urlForView("settings", pid));
      page("laptop", "Connect a device", urlForView("install", pid));
    }
    if (hub && project && path) {
      // Matched by what they do, not by the path they act on: typing a file's
      // name should find the file, not five actions about it.
      const name = path.slice(path.lastIndexOf("/") + 1);
      const act = (icon: string, label: string, run: () => void) =>
        add({ icon, label, hint: name, kind: "action", group: name, run });
      // canShare, not isFile: the toolbar button and this row are the same
      // action, so they must agree on folders and on who is offered it.
      if (canShare) act("share", "Share", shareNow);
      act("hist", "History", historyNow);
      if (isFile) act("download", "Download", () => downloadRef.current?.click());
      if (canPrint) act("printer", "Print", printNow);
      if (canCopy) act("copy", "Copy", copyNow);
    }
    if (hub) {
      for (const p of props.projects || []) {
        if (!project || p.id !== project.id) {
          add({ icon: "folder", label: p.name, kind: "project", group: "Projects", run: () => navigate("/" + p.id) });
        }
      }
    }
    if (config.auth?.enabled) {
      add({ icon: "power", label: "Sign out", kind: "action", group: "Account", run: () => (window.location.href = "/auth/logout") });
    }
    return items;
  }, [hub, project, path, isFile, canShare, canCopy, canPrint, config.auth?.enabled, props.projects, props.onClosePanel, shareNow, copyNow, printNow, historyNow]);
  const paletteRecent = useMemo(
    () => liveRecents(recents, summary?.files).map((r) => r.path).filter((p) => p !== path),
    [recents, summary, path],
  );

  /* ---- sidebar: last visit, pins, filter mode, row actions ---- */
  useEffect(() => {
    if (!pid) return;
    const leave = () => noteLeaving(pid);
    window.addEventListener("pagehide", leave);
    return () => {
      window.removeEventListener("pagehide", leave);
      leave();
    };
  }, [pid]);
  const activityOpen = route.view === "history" && !route.viewTarget;
  useEffect(() => {
    if (pid && activityOpen) markAllSeen(pid);
  }, [pid, activityOpen]);
  const commentCounts = useOpenCommentCounts(apiBase, !!pid && !!config.comments && pins.length > 0);
  const conflictsByPath = useMemo(() => {
    const m = new Map<string, number>();
    for (const c of summary?.conflicts ?? []) {
      m.set(c.original, (m.get(c.original) ?? 0) + 1);
    }
    return m;
  }, [summary?.conflicts]);
  const pinBadges = useMemo(
    () => ({ comments: commentCounts, conflicts: conflictsByPath }),
    [commentCounts, conflictsByPath],
  );
  const pinExists = useCallback(
    (p: string) => {
      if (!summary?.files || !Object.hasOwn(summary.files, p)) return true;
      return summary.files[p].live;
    },
    [summary],
  );
  const { query: filterQuery } = useSidebarSearch();
  useEffect(() => clearFilter, []);

  // New files go through upload/content, so they need uploads enabled on the
  // hub as well as write access to the folder they land in.
  const canWrite = hub && !!project && config.upload.enabled && atLeast(project.perm, "write");
  const canCreateIn = useCallback(
    (folder: string) =>
      !!project && atLeast(folderPerm(folder ? folder + "/" : "") ?? project.perm, "write"),
    [project, folderRules],
  );
  const newFile = useCallback(
    async (folder: string) => {
      const name = (await modalPrompt("New file", "File name", "untitled.md", "Create"))?.trim().replace(/^\/+/, "");
      if (!name) return;
      const p = (folder ? folder + "/" : "") + name;
      try {
        const existing = await getJSON<ResolveStatResult>(
          apiBase + "resolve?stat=1&path=" + encodeURIComponent(p),
        );
        if (existing.kind === "dir") {
          toast(p + " already exists", true);
          return;
        }
        if (existing.kind === "file" || existing.kind === "symlink") {
          navigate(urlForPath(p, project?.id, undefined, route.full, true));
          closeSidebarOnMobile();
          return;
        }
        if (existing.kind === "nfc_ambiguous") {
          toast(`Multiple files already match "${p}" in different Unicode forms — choose one from the file tree`, true);
          return;
        }
        if (existing.kind === "nfc_redirect" && existing.canonical_path) {
          if (existing.target_kind === "dir") {
            toast(existing.canonical_path + " already exists", true);
            return;
          }
          navigate(urlForPath(existing.canonical_path, project?.id, undefined, route.full, true));
          closeSidebarOnMobile();
          return;
        }
        if (existing.case_twins?.length) {
          toast(
            `A file named "${existing.case_twins[0].path}" already exists — macOS and Windows treat uppercase/lowercase names as the same file`,
            true,
          );
          return;
        }
      } catch (err) {
        toast("Could not check " + p + ": " + (err as Error).message, true);
        return;
      }
      try {
        const res = await putText(
          apiBase + "upload/content?path=" + encodeURIComponent(p),
          "",
          undefined,
          false,
          false,
          false,
          true,
        );
        await patchBrowseAndRevalidate(qc, apiBase, [{ path: p, op: "put", size: 0, time: new Date().toISOString() }]);
        const seeded: BlobText = res.sha ? { kind: "text", text: "", sha: res.sha } : { kind: "text", text: "" };
        qc.setQueryData(textQueryOptions(fileURLFor(apiBase, p)).queryKey, seeded);
        navigate(urlForPath(p, project?.id, undefined, false, true));
        closeSidebarOnMobile();
      } catch (err) {
        toast("Could not create " + p + ": " + (err as Error).message, true);
      }
    },
    [apiBase, project?.id, qc, route.full],
  );
  // A file row the pointer rests on is likely the next page: start its reads,
  // and on a press the editor chunk too for someone who could edit it.
  const prefetchRow = useCallback(
    (p: string, press: boolean) => {
      prefetchFile(qc, apiBase, p);
      if (press && canWrite) preloadEditorForPath(p);
    },
    [qc, apiBase, canWrite],
  );
  const treeActions = useMemo<TreeActions>(
    () => ({
      open: (p) => {
        props.onClosePanel?.();
        openPath(p);
      },
      newFile: canWrite ? newFile : undefined,
      canCreateIn,
      pinned: pid ? (p) => pinsOf(pid).includes(p) : undefined,
      togglePin: pid ? (p) => togglePin(pid, p) : undefined,
      copyPath: async (p) => {
        const ok = await copyText(p);
        toast(ok ? "Path copied" : p, !ok);
      },
      copyShareLink:
        hub && project && atLeast(project.perm, "write")
          ? async (p) => {
              const existing = (shares || []).find((x) => x.path === p);
              if (existing) {
                const ok = await copyText(existing.url);
                toast(ok ? "Share link copied" : existing.url, !ok);
                return;
              }
              // No link yet: minting one is the share dialog's job.
              props.onClosePanel?.();
              openPath(p);
              setShareOpen(true);
            }
          : undefined,
      history: hub && project ? (p) => openHistory(p) : undefined,
      insights: hub && project ? (p) => navigate(urlForView("dashboard", project.id, p)) : undefined,
      remove: canRestore ? onRemove : undefined,
      prefetch: prefetchRow,
    }),
    // eslint-disable-next-line react-hooks/exhaustive-deps
    [canWrite, newFile, canCreateIn, pid, hub, project, shares, openPath, openHistory, canRestore, onRemove, props.onClosePanel, prefetchRow],
  );

  /* ---- "⋯ More" menu (secondary actions on narrow screens) ---- */
  useEffect(() => {
    if (!moreOpen) return;
    const close = () => setMoreOpen(false);
    document.addEventListener("click", close);
    return () => document.removeEventListener("click", close);
  }, [moreOpen]);

  /* ---- content view ---- */
  const isFolderFn = useCallback(
    (p: string) => {
      if (!p) return true;
      if (p === treePath && statQ.data) return statQ.data.kind === "dir";
      return dirPages.has(p + "/");
    },
    [treePath, statQ.data, dirPages],
  );
  // One column decision per route (see <Page> in shell.tsx). File views also
  // carry the markdown typography class, which used to sit on #content itself
  // — putting the width there made the gutter eat into the reading column, so
  // .md pages ran 80px narrower than every other page.
  let pageWidth: PageWidth = "app";
  let pageClass: string | undefined;
  let view: ReactNode;
  if (panel) {
    view = panel.body;
  } else if (route.view === "dashboard") {
    // Data-dense: the treemap and hot path sit side by side.
    pageWidth = "wide";
    view = (
      <Insights
        apiBase={apiBase}
        devices={devices}
        scope={route.viewTarget || ""}
        installHref={project ? urlForView("install", project.id) : undefined}
        onOpenFile={openPath}
        onOpenFolder={openPath}
        onOpenHistory={openHistory}
      />
    );
  } else if (route.view === "history") {
    // the wide column: the feed and its change panel side by side (style.css .activity)
    pageWidth = "wide";
    pageClass = "activity-page";
    view = (
      <HistoryView
        apiBase={apiBase}
        target={route.viewTarget || ""}
        isFolder={isFolderFn}
        projectId={project?.id}
        onOpen={openPath}
        onMeta={setMeta}
        onRendered={onRendered}
        restore={canRestore ? { onRestore, busy: restoring } : undefined}
        remove={canRestore ? { onRemove, busy: removing } : undefined}
        undoRun={canRestore ? { onUndoRun, busy: undoingRun } : undefined}
        filters={route.filters}
        linkFor={(p, v) => urlForPath(p, project?.id, v)}
        /* push, not replace: a filter is a navigation, and Back undoes it */
        onFilters={(f) => navigate(urlForView("history", project?.id, route.viewTarget || "", f))}
      />
    );
  } else if (path) {
    if ((!statLoaded && !speculativeFile) || nfcTwin || stat?.kind === "moved") {
      view = MD_EXT.test(path) ? <FileSkeleton /> : <div className="empty">Loading…</div>;
    } else if (ambiguousNfcTwins) {
      const unicodeForm = (s: string) =>
        s === s.normalize("NFC") ? "NFC" : s === s.normalize("NFD") ? "NFD" : "mixed Unicode";
      view = (
        <div className="notfound" id="ambiguous-nfc">
          <h1>Multiple entries match this name</h1>
          <p>
            <code>{path}</code> matches {ambiguousNfcTwins.length} stored paths with different Unicode normalization. Choose the exact entry to open:
          </p>
          <div className="vb-actions" style={{ justifyContent: "center", flexWrap: "wrap", marginTop: 12 }}>
            {ambiguousNfcTwins.map((c) => (
              <button
                key={c.path}
                type="button"
                className="pbtn"
                onClick={() =>
                  navigate(
                    urlForPath(c.path, project?.id, version, route.full, c.kind === "file" && route.editing) + window.location.hash,
                  )
                }
              >
                {c.kind === "dir" ? `${c.path}/` : c.path} ({unicodeForm(c.path)})
              </button>
            ))}
          </div>
        </div>
      );
    } else if (isMissing) {
      view = (
        <div className="notfound">
          <h1>Couldn't find that</h1>
          <p>
            <code>{path}</code> isn't in this project right now.
          </p>
          <p className="nf-sub">
            If it was just created, it may still be uploading or syncing
            from a teammate's device — refresh or check again in a moment.
          </p>
          <button
            className="pbtn"
            onClick={() => {
              void qc.invalidateQueries({ queryKey: ["resolveStat", apiBase, path] });
              void qc.invalidateQueries({ queryKey: ["dir", apiBase] });
              void qc.invalidateQueries({ queryKey: ["summary", apiBase] });
            }}
          >
            Check again
          </button>
        </div>
      );
    } else if (isDir) {
      view = ( // structured view — default app column; read is for rendered files only
        <FolderListing
          title={path.split("/").pop() || path}
          path={path}
          dirPage={folderListingPage}
          conflicts={summary?.conflicts}
          heatMap={heatMap}
          folders={folderRules}
          hub={hub && !!project}
          apiBase={apiBase}
          onOpen={openPath}
          onFullHistory={openHistory}
          onLoadMore={() => void onLoadMore(listingPrefix, "name")}
          loadingMore={loadingMore.has(listingPrefix)}
          onRendered={onRendered}
          onPrefetch={prefetchRow}
        />
      );
    } else {
      // A PDF page is unreadable squeezed into the 768px reading column.
      pageWidth = HTML_EXT.test(path) || PDF_EXT.test(path) ? "wide" : "read";
      pageClass = "markdown";
      // Fullscreen gives the window to everything that is not prose. Markdown
      // keeps its measure: a 2000px line is unreadable, and what prose gains
      // here is the removed chrome, not a wider column.
      if (full && !MD_EXT.test(path)) pageClass += " bleed";
      const conflict = parseConflict(path);
      view = (
        <>
          {version && (
            <VersionBanner
              apiBase={apiBase}
              path={path}
              version={version}
              onViewCurrent={() => openPath(path)}
              onRestore={
                canRestore && atLeast(folderPerm(path) ?? project?.perm, "write")
                  ? () => {
                      const here = window.location.pathname + window.location.search;
                      void onRestore(path, version, !isFile).then((ok) => {
                        if (ok && window.location.pathname + window.location.search === here) {
                          openPath(path);
                        }
                      });
                    }
                  : undefined
              }
            />
          )}
          {!version && !conflict && conflictCopies.length > 0 && (
            <div className="banner" role="status">
              Other edits to this file were preserved separately.{" "}
              {conflictCopies.map((copyPath) => (
                <Button key={copyPath} variant="link" onClick={() => openPath(copyPath)}>
                  Resolve conflict copy
                </Button>
              ))}
            </div>
          )}
          {conflict && (
            <ConflictBanner
              conflict={conflict}
              apiBase={apiBase}
              conflictPath={path}
              canEdit={canEdit}
              onResolved={(target) => openPath(target)}
              originalHref={originalExists ? () => openPath(conflict.original) : undefined}
            />
          )}
          {(() => {
            const file = (
              <FileView
                apiBase={apiBase}
                path={path}
                version={version}
                heatMap={heatMap}
                symlink={fileSymlink}
                fileSize={fileSize}
                projectId={project?.id}
                onOpenFile={openLink}
                onMeta={setMeta}
                onRendered={onRendered}
                editing={editing}
                editSource={editSource}
                me={editorIdentity}
                commentable={commentsOn}
                flushRef={editFlushRef}
                statLoaded={statLoaded}
              />
            );
            if (!commentsOn) return file;
            return (
              <CommentSurface
                apiBase={apiBase}
                path={path}
                framed={HTML_EXT.test(path)}
                lines={!MD_EXT.test(path) && !HTML_EXT.test(path) && !CSV_EXT.test(path)}
                threads={fileThreads}
                focus={commentFocus}
                onFocus={setCommentFocus}
                onOpenPanel={openComments}
                picking={picking}
                onPicking={setPicking}
              >
                {file}
              </CommentSurface>
            );
          })()}
        </>
      );
    }
  } else if (isHome) {
    // Two columns once there is something to summarise; the first-run guide
    // keeps the column /install renders it in.
    if ((summary?.file_count ?? 0) > 0) pageWidth = "wide";
    view = (
      <Home
        project={project!}
        summary={summary}
        rootDir={rootListingPage}
        homeInsights={homeInsights}
        heatMap={heatMap}
        folders={folderRules}
        me={config.me}
        comments={!!config.comments}
        existing={route.connect === "existing"}
        onOpen={openPath}
        onFullHistory={openHistory}
        onLoadMoreRoot={() => void onLoadMore("", "name")}
        loadingMoreRoot={loadingMore.has("")}
        onRendered={onRendered}
      />
    );
  } else {
    view = <div className="empty">Select a file to read it.</div>;
  }

  // Arriving here by redirect: say so, or the URL silently changed under a
  // reader who typed the other one. Above whatever the destination renders,
  // so a moved folder gets it too.
  if (movedFrom && movedFrom.to === path) {
    view = (
      <>
        <div className="vbanner" role="status">
          <span className="vb-icon">
            <Icon name="link" />
          </span>
          <div className="vb-text">
            <b>Moved from {movedFrom.from}</b>
            <span>The URL has been updated.</span>
          </div>
        </div>
        {view}
      </>
    );
  }

  const crumb = panel ? (
    panel.crumb
  ) : path ? (
    <>
      <Breadcrumbs path={path} onOpenFolder={openPath} />
      {hub && isFile && !version && !editing && (
        <span className="sync-pill" title="This file is on the hub and syncing to every device">
          Synced
        </span>
      )}
    </>
  ) : route.view === "dashboard" ? (
    "Insights — " + (route.viewTarget || project?.name || "")
  ) : route.view === "history" ? (
    "Activity — " + historyTitle(route.viewTarget || "", isFolderFn)
  ) : isHome ? (
    project!.name
  ) : null;

  const topbar = (
    <Topbar
      // The desktop window has no browser chrome, so back/forward live here
      // (the app menu's ⌘[ / ⌘] drive the same history).
      nav={
        config.desktop ? (
          <span id="nav-btns">
            <button className="nav-btn" title="Back (⌘[)" aria-label="Back" onClick={() => history.back()}>
              <Icon name="chevl" />
            </button>
            <button className="nav-btn" title="Forward (⌘])" aria-label="Forward" onClick={() => history.forward()}>
              <Icon name="chev" />
            </button>
          </span>
        ) : undefined
      }
      crumb={crumb}
      meta={meta}
      actions={
        <>
          <PresenceBar people={people} path={path} />
          {commentsOn && (
            <Button
              id="comments-btn"
              variant="toolbar"
              className="ghost"
              title={openThreads ? `${openThreads} open comment${openThreads === 1 ? "" : "s"}` : "Comments"}
              aria-label="Comments"
              aria-pressed={commentsOpen}
              onClick={() => setCommentsOpen((o) => !o)}
            >
              <Icon name="comment" /> <span className="lbl">Comments</span>
              {openThreads > 0 && <span className="cm-count">{openThreads}</span>}
            </Button>
          )}
          {canHistory && (isFile || (!path && !route.view)) && (
            <Button id="history-btn" variant="toolbar" className="ghost" title="History" aria-label="History" onClick={historyNow}>
              <Icon name="hist" /> <span className="lbl">History</span>
            </Button>
          )}
          {canEdit && (editing || !NO_EDIT_EXT.test(path)) && (
            <Button
              id="edit-btn"
              variant="toolbar"
              onPointerEnter={() => {
                if (editing) return;
                preloadEditorForPath(path);
                prefetchEditText(qc, apiBase, path);
              }}
              onPointerDown={() => {
                if (editing) return;
                preloadEditorForPath(path);
                prefetchEditText(qc, apiBase, path);
              }}
              onFocus={() => {
                if (editing) return;
                preloadEditorForPath(path);
                prefetchEditText(qc, apiBase, path);
              }}
              title={editing ? "Stop editing" : "Edit this file"}
              onClick={async () => {
                if (!editing) {
                  navigate(urlForPath(path, project?.id, version, route.full, true));
                  return;
                }
                // Save and leave, once the save has settled: an answer that
                // opens a question (ShrinkDialog) keeps the user here.
                const flush = editFlushRef.current;
                if (flush && leavingFlushRef.current === flush) return;
                leavingFlushRef.current = flush;
                try {
                  const herePath = window.location.pathname;
                  let okToLeave = true;
                  try {
                    okToLeave = await (flush?.() ?? Promise.resolve(true));
                  } catch {
                    // The editor's own teardown still sends what it holds.
                  }
                  if (!okToLeave) return; // unsaved or shrink dialog open: stay here
                  // Left this edit route already (clicked another file/view): stay there.
                  if (window.location.pathname !== herePath) return;
                  const fullNow = new URLSearchParams(window.location.search).get("full") === "1";
                  navigate(urlForPath(path, project?.id, version, fullNow, false));
                } finally {
                  if (leavingFlushRef.current === flush) leavingFlushRef.current = null;
                }
              }}
            >
              {!editing && <Icon name="pencil" />} <span className="lbl-keep">{editing ? "Done" : "Edit"}</span>
            </Button>
          )}
          {/* The escape hatch, offered only while actually editing an HTML
              file. Click-to-edit cannot add a section or repair a tag, and
              without a way down to the markup the answer to either would be
              "go and find a synced device". */}
          {editing && HTML_EXT.test(path) && (
            <Button
              id="edit-source-btn"
              variant="toolbar"
              onPointerEnter={() => {
                if (editSource) preloadVisualEditor();
                else preloadTextEditor();
              }}
              onFocus={() => {
                if (editSource) preloadVisualEditor();
                else preloadTextEditor();
              }}
              title={
                editSource
                  ? "Back to editing the page"
                  : "Edit this file's HTML markup"
              }
              onClick={async () => {
                const flush = editFlushRef.current;
                if (flush && leavingFlushRef.current === flush) return;
                leavingFlushRef.current = flush;
                try {
                  const herePath = window.location.pathname;
                  let okToSwitch = true;
                  try {
                    okToSwitch = await (flush?.() ?? Promise.resolve(true));
                  } catch {
                    okToSwitch = false;
                  }
                  if (!okToSwitch || window.location.pathname !== herePath) return;
                  setEditSource((e) => !e);
                } finally {
                  if (leavingFlushRef.current === flush) leavingFlushRef.current = null;
                }
              }}
            >
              {editSource ? "Edit page" : "Edit source"}
            </Button>
          )}
          {/* The one primary action on the page. */}
          {canShare && (
            <Button id="share-btn" variant="primary" title="Share" aria-label="Share" onClick={shareNow}>
              <Icon name="link" /> <span className="lbl">Share</span>
            </Button>
          )}
          {canFull && (
            <Button
              id="full-btn"
              ref={fullBtnRef}
              variant="toolbar"
              className="icon-only"
              title="Fullscreen"
              aria-label="Fullscreen"
              onClick={enterFull}
            >
              <Icon name="expand" />
            </Button>
          )}
          {canDownload && (
            <a id="download" hidden download href={downloadURL} ref={downloadRef}>
              Download
            </a>
          )}
          {canPrint && !printsInPlace && (
            <a id="print" hidden target="_blank" rel="noopener" href={printURL} ref={printRef}>
              Print
            </a>
          )}
          {canMore && (
            <Button
              id="more-btn"
              variant="toolbar"
              className="icon-only"
              title="More actions"
              aria-label="More actions"
              onClick={(e) => {
                e.stopPropagation();
                setMoreOpen(!moreOpen);
              }}
            >
              <Icon name="dots" />
            </Button>
          )}
          {moreOpen && (
            <div id="more-menu" role="menu">
              {canHistory && (
                <button className="more-item" onClick={historyNow}>
                  History
                </button>
              )}
              {canDownload && (
                <button className="more-item" onClick={() => downloadRef.current?.click()}>
                  Download
                </button>
              )}
              {canPrint && (
                <button id="print-item" className="more-item" onClick={printNow}>
                  Print
                </button>
              )}
              {webBase && (
                <button className="more-item" onClick={copyWebLink}>
                  Copy web link
                </button>
              )}
              {canCopy && (
                <button className="more-item" onClick={copyNow}>
                  Copy
                </button>
              )}
              {hub && !!project && (
                <button
                  className="more-item"
                  onClick={() => {
                    props.onClosePanel?.();
                    navigate(urlForView("dashboard", project?.id, path));
                  }}
                >
                  Insights
                </button>
              )}
            </div>
          )}
        </>
      }
    />
  );

  return (
    <>
      <AppShell
        vault={props.sidebar.vault}
        projectsNav={props.sidebar.projectsNav}
        orgBar={props.sidebar.orgBar}
        rail={
          <RailBase top={props.sidebar.railTop}>
            {props.sidebar.railNav}
            <PinnedRail pins={pins} badges={pinBadges} onOpen={treeActions.open} />
          </RailBase>
        }
        tree={
          <>
            {!hub && <SidebarSearch />}
            {filterQuery.trim() ? (
              <TreeFilter apiBase={apiBase} query={filterQuery} onOpen={treeActions.open} />
            ) : (
              <>
                {pid && (
                  <Pinned
                    pins={pins}
                    badges={pinBadges}
                    exists={pinExists}
                    currentPath={treePath}
                    onOpen={treeActions.open}
                    onUnpin={(p) => togglePin(pid, p)}
                  />
                )}
                {pid && (
                  <div className="sb-section files-head">
                    <span>Files</span>
                    <button
                      className={"tact" + (treeOrder === "recent" ? " on" : "")}
                      id="tree-sort-btn"
                      aria-label={treeOrder === "recent" ? "Sort by name" : "Sort by most recently changed"}
                      aria-pressed={treeOrder === "recent"}
                      title={treeOrder === "recent" ? "Sorted by most recently changed" : "Sorted by name"}
                      onClick={() => setTreeOrder(treeOrder === "recent" ? "name" : "recent")}
                    >
                      <Icon name="sort" />
                    </button>
                    {canWrite && (
                      <button
                        className="tact"
                        id="new-file-root"
                        aria-label="New file"
                        title="New file"
                        onClick={() => newFile("")}
                      >
                        <Icon name="fileplus" />
                      </button>
                    )}
                  </div>
                )}
                <FileTree
                  dirPages={dirPages}
                  sysDirPages={sysDirPages}
                  summary={summary}
                  expanded={expanded}
                  onToggle={onToggle}
                  currentPath={treePath}
                  listingShowing={listingShowing}
                  restricted={restrictedDirs}
                  order={treeOrder}
                  keepEntry={stat?.entry}
                  keepIsDir={isDir}
                  onLoadMore={(prefix, includeSystem) => void onLoadMore(prefix, undefined, includeSystem)}
                  loadingMore={loadingMore}
                  actions={treeActions}
                />
              </>
            )}
          </>
        }
        topbar={topbar}
        exit={
          full ? (
            <button id="exit-full" ref={exitRef} onClick={exitFull} aria-label="Exit fullscreen">
              <Icon name="shrink" />
              <span className="lbl">Exit</span>
              <kbd>esc</kbd>
            </button>
          ) : undefined
        }
        contentRef={contentRef}
        onContentScroll={onScroll}
      >
        <Page
          width={pageWidth}
          className={pageClass}
          style={pageWidth === "read" && readWidth !== null ? ({ "--page-read": readWidth + "px" } as CSSProperties) : undefined}
        >
          {!panel && isFile && (
            <ShareBanner
              shares={fileShares}
              canRevoke={!!project && atLeast(project.perm, "write")}
              onChanged={refreshShares}
            />
          )}
          {view}
          {/* Last, so nothing that reads .page's first child mistakes a handle for the document. */}
          {pageWidth === "read" && <WidthHandles width={readWidth} onChange={setReadWidth} />}
        </Page>
      </AppShell>
      {shareOpen && project && (
        <ShareDialog
          project={project}
          path={path}
          isDir={isDir}
          shares={shares || []}
          onChanged={refreshShares}
          onOpenFolder={(p) => navigate(urlForPath(p, project.id))}
          onClose={() => {
            setShareOpen(false);
            // The dialog may have minted or revoked; refresh so the banner
            // agrees with what it just showed.
            refreshShares();
          }}
        />
      )}
      {commentsOn && commentsOpen && (
        <CommentPanel
          apiBase={apiBase}
          path={path}
          threads={fileThreads}
          focus={commentFocus}
          onFocus={setCommentFocus}
          onClose={() => {
            setCommentsOpen(false);
            setPicking(false);
          }}
          framed={HTML_EXT.test(path)}
          picking={picking}
          onPicking={setPicking}
          me={config.me?.email}
          admin={atLeast(project?.perm, "admin")}
        />
      )}
      <Palette
        open={paletteOpen}
        onClose={() => setPaletteOpen(false)}
        candidates={paletteCandidates}
        apiBase={live ? apiBase : ""}
        onOpenPath={openPath}
        recent={paletteRecent}
        initialQuery={paletteQuery}
      />
    </>
  );
}

/* The element a #fragment names, inside the content pane: the rendered
   document first (an app control's id must not win over a heading's), then
   the pane. An exact id, else the hub's slug of it — `#Target Heading` and
   `#target-heading` reach the same heading. */
function findAnchor(c: HTMLElement, id: string): HTMLElement | null {
  const ids = [id];
  const slug = headingSlug(id);
  if (slug !== id) ids.push(slug);
  for (const scope of [c.querySelector<HTMLElement>(".fv-prose"), c]) {
    if (!scope) continue;
    for (const v of ids) {
      const el = scope.querySelector<HTMLElement>(`[id="${CSS.escape(v)}"]`);
      if (el) return el;
    }
  }
  return null;
}
