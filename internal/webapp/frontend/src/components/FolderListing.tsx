import { useEffect } from "react";
import type { DirListDir, DirListFile, DirPage, FolderRule, HeatMap, SummaryConflict } from "../api/types";
import { heatFor, heatLevel, heatText, useFolderHistory } from "../hooks/useBrowse";
import { parseConflict } from "../lib/conflict";
import { HEAT_DISCLOSURE, staleNote } from "../lib/heat";
import { parentOf } from "../lib/treeview";
import { humanSize } from "../util";
import { Icon } from "./shell";
import { HistoryRow } from "./HistoryRow";
import { useHoverPrefetch } from "./FileTree";

type ListingItem =
  | (DirListDir & { dir: true })
  | (DirListFile & { dir: false });

export function FolderListing(props: {
  title: string;
  path: string;
  dirPage: DirPage | undefined;
  conflicts?: SummaryConflict[];
  heatMap: HeatMap | null;
  /* Folder rules, so a restricted folder says so where you can see it.
     Settings no longer lists them, and a rule you cannot find is a rule you
     will be surprised by. Already fetched once for the project, passed down
     the same way heatMap is. */
  folders: FolderRule[];
  hub: boolean; // hub feeds exist; a plain-folder viewer has no journals
  apiBase: string;
  onOpen: (path: string, version?: string) => void;
  onFullHistory: (prefix: string) => void;
  onLoadMore?: () => void;
  loadingMore?: boolean;
  onRendered?: () => void; // scroll restoration: content height just grew
  // Start loading a file row's content on hover, and its editor on press.
  onPrefetch?: (path: string, press: boolean) => void;
}) {
  const { title, path, dirPage, conflicts, heatMap, folders, onOpen } = props;
  const hover = useHoverPrefetch(props.onPrefetch);
  const prefix = path ? path + "/" : "";

  const dirList = (dirPage?.dirs ?? [])
    .slice()
    .sort((a, b) => a.name.localeCompare(b.name));
  const rawFiles = dirPage?.files ?? [];
  const fileSeen = new Set(rawFiles.map((f) => f.path));
  const extraConflicts: DirListFile[] = [];
  for (const c of conflicts ?? []) {
    if (parentOf(c.path) !== prefix || fileSeen.has(c.path)) continue;
    // On paginated directories, only inject conflict copies whose original is
    // on a loaded page (proven folded by the server); orphaned copies on later
    // pages are already counted in dirPage.file_count.
    if (dirPage?.has_more && !fileSeen.has(c.original)) continue;
    fileSeen.add(c.path);
    extraConflicts.push({
      name: c.path.slice(prefix.length),
      path: c.path,
      time: c.time,
    });
  }
  const fileList = [...rawFiles, ...extraConflicts].sort((a, b) => a.name.localeCompare(b.name));
  const kids: ListingItem[] = [
    ...dirList.map((d) => ({ ...d, dir: true as const })),
    ...fileList.map((f) => ({ ...f, dir: false as const })),
  ];

  const dirs = dirPage ? dirPage.dir_count : dirList.length;
  const files = dirPage ? dirPage.file_count + extraConflicts.length : fileList.length;
  const counts: string[] = [];
  if (dirs) counts.push(dirs + (dirs === 1 ? " folder" : " folders"));
  if (files) counts.push(files + (files === 1 ? " file" : " files"));
  const folderHeat = heatFor(heatMap, path, true);
  if (folderHeat) counts.push(heatText(folderHeat) + " in 30 days");
  // One sentence per page covers the summary count and every row count at
  // once; a full disclosure repeated down fifty dense rows would not fit and
  // would not be read. The rows keep it on the dot for anyone who meets a row
  // on its own (hover, screen reader).
  const anyHeat = !!folderHeat || kids.some((c) => heatFor(heatMap, c.path, c.dir));

  return (
    <div className="dirlist">
      <h1 className="dl-title">
        <span className="dl-title-icon">
          <Icon name="folder" />
        </span>
        <span>{title}</span>
      </h1>
      <p className="dl-sub">{dirPage ? counts.join(" · ") || "Empty folder" : "Loading…"}</p>
      {anyHeat && <p className="dl-heatnote">{HEAT_DISCLOSURE}</p>}
      {dirPage && kids.length === 0 ? (
        <div className="dl-empty">Nothing in this folder yet.</div>
      ) : (
        <div className="dl-items">
          {kids.map((c) => {
            let meta = "";
            if (c.dir) {
              const n = c.item_count;
              meta = n + (n === 1 ? " item" : " items");
            } else {
              meta = [c.size ? humanSize(c.size) : "", c.time ? new Date(c.time).toLocaleDateString() : ""]
                .filter(Boolean)
                .join(" · ");
            }
            const he = heatFor(heatMap, c.path, c.dir);
            if (he) meta = heatText(he) + (meta ? " · " + meta : "");
            const conflict = c.dir ? null : parseConflict(c.path);
            // A folder's OWN rule only — a rule on an ancestor already showed
            // its badge on the row that carries it, and repeating it on every
            // descendant would mark most of a restricted project.
            const rule = c.dir ? folders.find((r) => r.prefix === c.path + "/") : undefined;
            // Files only: a folder's heat is a subtree sum and it has no one
            // mtime to be stale against, which is also why the Dashboard
            // plots files only (BEA-119).
            const stale = c.dir ? "" : staleNote(he, c.time);
            return (
              <div
                key={c.path}
                className="dl-row"
                tabIndex={0}
                role="button"
                title={c.path}
                onClick={() => onOpen(c.path)}
                onPointerEnter={c.dir ? undefined : () => hover.enter(c.path)}
                onPointerLeave={c.dir ? undefined : hover.leave}
                onPointerDown={c.dir ? undefined : () => hover.press(c.path)}
                onKeyDown={(e) => {
                  if (e.key === "Enter" || e.key === " ") {
                    e.preventDefault();
                    onOpen(c.path);
                  }
                }}
              >
                <span className="ticon">
                  <Icon name={c.dir ? "folder" : "doc"} />
                </span>
                <span className="dl-name">{c.name}</span>
                {rule && (
                  /* Same rule as the conflict tag and the heat dot: the label
                     has to travel without a hover, so it is text with a real
                     aria-label rather than a glyph with a title. */
                  <span
                    className="dl-restricted"
                    aria-label={
                      rule.default === "none"
                        ? "Restricted folder: not shared with everyone in this workspace."
                        : "Restricted folder: everyone in this workspace can " + (rule.default || "read") + " here."
                    }
                    title={
                      rule.default === "none"
                        ? "Not shared with everyone — only the people on its list."
                        : "Everyone in this workspace can " + (rule.default || "read") + " here."
                    }
                  >
                    {rule.default === "none" ? "restricted" : rule.default || "shared"}
                  </span>
                )}
                {conflict && (
                  /* The one thing a strangely-named file needs at a glance:
                     that beardrive put it there on purpose. The page itself
                     explains what it is — same reasoning as the heat dot
                     below, the label has to travel without hover. */
                  <span
                    className="dl-conflict"
                    aria-label={"Conflict copy: a concurrent edit from " + (conflict.device || "another device") + " that beardrive preserved instead of dropping."}
                    title={"A concurrent edit from " + (conflict.device || "another device") + " that beardrive preserved instead of dropping."}
                  >
                    conflict copy
                  </span>
                )}
                {stale && (
                  /* Same reasoning as the dot below: the glyph carries a real
                     aria-label, because title= needs a hover that touch and
                     screen readers never give. */
                  <span
                    className="stalemark"
                    role="img"
                    aria-label={"Warning: " + stale}
                    title={"Read often, but " + stale}
                  >
                    ⚠
                  </span>
                )}
                {he && (
                  /* title= needs hover, which touch never gives and screen
                     readers never see — the dot carries its own name. */
                  <span
                    className={"heatdot lvl" + heatLevel(he)}
                    role="img"
                    aria-label={heatText(he) + " in 30 days. " + HEAT_DISCLOSURE}
                    title={heatText(he) + " in 30 days. " + HEAT_DISCLOSURE}
                  />
                )}
                <span className="dl-meta">{meta}</span>
              </div>
            );
          })}
        </div>
      )}
      {dirPage?.has_more && props.onLoadMore && (
        <button className="ai-btn dl-more" onClick={props.onLoadMore} disabled={props.loadingMore}>
          {props.loadingMore ? "Loading…" : "Show more"}
        </button>
      )}
      {props.hub && (
        <FolderHistory
          apiBase={props.apiBase}
          prefix={path + "/"}
          onOpen={onOpen}
          onFullHistory={() => props.onFullHistory(path + "/")}
          onRendered={props.onRendered}
        />
      )}
    </div>
  );
}

/* The folder's change feed, straight from the journals: files added,
   edited, and deleted anywhere under it, newest first. */
function FolderHistory(props: {
  apiBase: string;
  prefix: string;
  onOpen: (path: string, version?: string) => void;
  onFullHistory: () => void;
  onRendered?: () => void;
}) {
  const entries = useFolderHistory(props.apiBase, props.prefix, true);
  const { onRendered } = props;
  useEffect(() => {
    // The feed adds height after the listing rendered; a restored scroll
    // position (back/forward) may only fit now.
    if (entries && entries.length && onRendered) onRendered();
  }, [entries, onRendered]);
  if (!entries || entries.length === 0) return null;
  return (
    <div className="dl-history">
      <h3 className="dl-h3">Recent changes</h3>
      <div className="history dl-hlist">
        {entries.map((e, i) => (
          <HistoryRow key={i} entry={e} apiBase={props.apiBase} onOpen={props.onOpen} />
        ))}
      </div>
      <button className="ai-btn dl-more" onClick={props.onFullHistory}>
        Full history
      </button>
    </div>
  );
}
