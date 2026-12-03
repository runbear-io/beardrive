import { useMemo, useState, type ReactNode } from "react";
import { useQuery } from "@tanstack/react-query";
import { getJSON, HttpError } from "../api/http";
import { diffBase } from "../lib/activity";
import { diffText, type DiffLine } from "../lib/diff";
import { blobURL, fetchBlobText, useBlobText, type BlobText } from "../hooks/useBlob";
import type { Node } from "../api/types";
import { handleLinkClick, transformHTML } from "./FileView";
import { navigate } from "../nav";
import { urlForPath } from "../router";

/* What actually changed between one version of a file and the one before
   it: a line diff, computed in the browser from the two blobs the history
   response already named. Mounted only once a row is expanded — nothing
   here fetches until then. */

function basename(path: string): string {
  return path.slice(path.lastIndexOf("/") + 1);
}

// Both versions, side by side, for the cases we cannot diff.
function Downloads({ apiBase, path, prev, cur }: { apiBase: string; path: string; prev: string; cur: string }) {
  const name = basename(path);
  return (
    <span className="dv-dl">
      <a href={blobURL(apiBase, prev, name, true)}>download previous</a>
      <a href={blobURL(apiBase, cur, name, true)}>download this version</a>
    </span>
  );
}

// A separate keyed body gives each pair of versions its own expanded folds.
// Only context is hidden; the original line numbers and change counts remain.
function DiffLines({ lines }: { lines: DiffLine[] }) {
  const [expanded, setExpanded] = useState<Set<number>>(() => new Set());
  const rows: ReactNode[] = [];
  for (let i = 0; i < lines.length; i++) {
    const l = lines[i];
    if (l.op === "=") {
      let end = i + 1;
      while (end < lines.length && lines[end].op === "=") end++;
      if (end - i > 8 && !expanded.has(i)) {
        const start = i;
        const from = i + 3;
        const to = end - 3;
        for (let k = i; k < from; k++) rows.push(lineRow(lines[k], k));
        rows.push(
          <div key={"fold-" + start} className="dv-line dv-fold">
            <button
              type="button"
              className="diff-fold"
              aria-expanded={false}
              style={{ width: "100%", minHeight: 32, whiteSpace: "normal", background: "var(--hover)", color: "var(--accent-ink)", border: 0, font: "inherit", cursor: "pointer" }}
              onClick={(ev) => {
                ev.stopPropagation();
                setExpanded((old) => new Set([...old, start]));
              }}
            >
              Show {to - from} unchanged lines
            </button>
          </div>,
        );
        for (let k = to; k < end; k++) rows.push(lineRow(lines[k], k));
        i = end - 1;
        continue;
      }
      // An expanded run must not be re-folded at its second line.
      for (let k = i; k < end; k++) rows.push(lineRow(lines[k], k));
      i = end - 1;
      continue;
    }
    rows.push(lineRow(l, i));
  }
  return <>{rows}</>;
}

function lineRow(l: DiffLine, i: number) {
  return (
    <div key={i} className={"dv-line dv-" + (l.op === "=" ? "ctx" : l.op === "+" ? "ins" : "rm")}>
      <span className="dv-n">{l.an ?? ""}</span>
      <span className="dv-n">{l.bn ?? ""}</span>
      <span className="dv-mark">{l.op === "=" ? " " : l.op}</span>
      <span className="dv-text">{l.line || " "}</span>
    </div>
  );
}

export function DiffView({
  apiBase,
  path,
  prev,
  cur,
}: {
  apiBase: string;
  path: string;
  prev: string; // sha of the previous version of this path
  cur: string; // sha of the version this row describes
}) {
  const a = useBlobText(apiBase, prev, true);
  const b = useBlobText(apiBase, cur, true);
  const ready = a.data?.kind === "text" && b.data?.kind === "text";
  const result = useMemo(
    () =>
      a.data?.kind === "text" && b.data?.kind === "text"
        ? diffText(a.data.text, b.data.text)
        : null,
    [a.data, b.data],
  );

  if (a.error || b.error) {
    return <div className="dv dv-msg">Could not load one of the versions.</div>;
  }
  if (!a.data || !b.data) return <div className="dv dv-msg">Loading changes…</div>;
  if (!ready) {
    const tooLarge = a.data.kind === "too-large" || b.data.kind === "too-large";
    return (
      <div className="dv dv-msg">
        {tooLarge ? "Too large to diff — download to compare." : "Binary file — no diff available."}
        <Downloads apiBase={apiBase} path={path} prev={prev} cur={cur} />
      </div>
    );
  }
  const { lines, add, del } = result!;
  return (
    <div className="dv">
      <div className="dv-head">
        <span className="dv-stat">
          <span className="dv-add">+{add}</span> <span className="dv-del">−{del}</span>
        </span>
        {add === 0 && del === 0 && <span className="dv-same">No line changes</span>}
      </div>
      <div className="dv-body">
        <DiffLines key={prev + ":" + cur} lines={lines} />
      </div>
    </div>
  );
}

/* The +N −M of one change, for a row that wants the size of an edit without
   its lines. Shares DiffView's blob cache, so opening the diff afterwards
   costs nothing. `base` is diffBase's answer: "" counts every line as added
   (a first version), undefined counts nothing (a predecessor nobody named). */
const MAX_DIFF_STAT_INFLIGHT = 4;
let diffStatInflight = 0;
const diffStatQueue: Array<() => void> = [];

function drainDiffStatQueue() {
  while (diffStatInflight < MAX_DIFF_STAT_INFLIGHT && diffStatQueue.length > 0) {
    const start = diffStatQueue.shift()!;
    start();
  }
}

function withDiffStatLimit<T>(run: () => Promise<T>, signal?: AbortSignal): Promise<T> {
  if (signal?.aborted) return Promise.reject(new DOMException("Aborted", "AbortError"));
  if (diffStatInflight < MAX_DIFF_STAT_INFLIGHT) {
    diffStatInflight += 1;
    return run().finally(() => {
      diffStatInflight -= 1;
      drainDiffStatQueue();
    });
  }
  return new Promise<T>((resolve, reject) => {
    let active = true;
    const onAbort = () => {
      if (!active) return;
      active = false;
      const idx = diffStatQueue.indexOf(kick);
      if (idx >= 0) diffStatQueue.splice(idx, 1);
      reject(new DOMException("Aborted", "AbortError"));
    };
    const kick = () => {
      signal?.removeEventListener("abort", onAbort);
      if (!active) return;
      active = false;
      diffStatInflight += 1;
      run()
        .then(resolve, reject)
        .finally(() => {
          diffStatInflight -= 1;
          drainDiffStatQueue();
        });
    };
    signal?.addEventListener("abort", onAbort, { once: true });
    diffStatQueue.push(kick);
  });
}

function useDiffStatBlob(apiBase: string, sha: string | undefined, enabled: boolean) {
  return useQuery<BlobText>({
    queryKey: ["blob", apiBase, sha],
    queryFn: ({ signal }) => withDiffStatLimit(() => fetchBlobText(blobURL(apiBase, sha!), false, signal), signal),
    enabled: enabled && !!sha,
    staleTime: Infinity,
    gcTime: 5 * 60_000,
    retry: false,
  });
}

export function useDiffStat(apiBase: string, base: string | undefined, cur: string | undefined, enabled: boolean) {
  const a = useDiffStatBlob(apiBase, base, enabled && !!base);
  const b = useDiffStatBlob(apiBase, cur, enabled && base !== undefined);
  return useMemo(() => {
    if (base === undefined || b.data?.kind !== "text") return null;
    if (!base) return diffText("", b.data.text);
    if (a.data?.kind !== "text") return null;
    return diffText(a.data.text, b.data.text);
  }, [a.data, b.data, base]);
}

export function DiffStat({ add, del }: { add: number; del: number }) {
  return (
    <span className="hstat">
      {add > 0 && <span className="dv-add">+{add}</span>}
      {del > 0 && <span className="dv-del">−{del}</span>}
    </span>
  );
}

const TABS = [
  ["changes", "Changes"],
  ["rendered", "Rendered"],
  ["full", "Full file"],
] as const;
type Tab = (typeof TABS)[number][0];

/* The diff side panel's body: the same change three ways. Rendered asks the
   hub to render that exact version (markdown) or shows it as an image;
   everything else has no rendered form and says so. */
export function DiffTabs({
  apiBase,
  path,
  kind,
  prev,
  cur,
  flatFiles,
  projectId,
  onOpenFile,
}: {
  apiBase: string;
  path: string;
  kind: string;
  prev?: string;
  cur?: string; // absent for a delete: the panel then shows what was removed
  flatFiles: Node[];
  projectId?: string;
  onOpenFile: (path: string) => void;
}) {
  const [tab, setTab] = useState<Tab>("changes");
  const shown = cur || prev;
  return (
    <div className="dtabs">
      <div className="dtabs-bar" role="tablist">
        {TABS.map(([k, label]) => (
          <button key={k} type="button" role="tab" aria-selected={tab === k} onClick={() => setTab(k)}>
            {label}
          </button>
        ))}
      </div>
      <div className="dtabs-body">
        {tab === "changes" &&
          (cur && prev ? (
            <DiffView apiBase={apiBase} path={path} prev={prev} cur={cur} />
          ) : (
            <div className="dv dv-msg">
              {!cur
                ? "This change deleted the file."
                : diffBase(kind, prev) === ""
                  ? "First version — nothing to compare against."
                  : "Earlier version not loaded — nothing to compare against here."}
            </div>
          ))}
        {tab === "rendered" && shown && (
          <Rendered apiBase={apiBase} path={path} sha={shown} flatFiles={flatFiles} projectId={projectId} onOpenFile={onOpenFile} />
        )}
        {tab === "full" && shown && <FullFile apiBase={apiBase} sha={shown} />}
      </div>
    </div>
  );
}

/* The same string transform and delegated link handling as the file page's
   ?v= view, so links and [[wikilinks]] in a past version resolve against the
   file's path and open in-app. Like that view, relative images point at the
   files as they are now — a version pins only this file's own bytes. */
function Rendered({
  apiBase,
  path,
  sha,
  flatFiles,
  projectId,
  onOpenFile,
}: {
  apiBase: string;
  path: string;
  sha: string;
  flatFiles: Node[];
  projectId?: string;
  onOpenFile: (path: string) => void;
}) {
  const md = /\.(md|markdown)$/i.test(path);
  const img = /\.(png|jpe?g|gif|webp|svg)$/i.test(path);
  const { data, error } = useQuery({
    queryKey: ["render", apiBase, path, sha],
    queryFn: () => getJSON<{ html: string }>(apiBase + "render?path=" + encodeURIComponent(path) + "&sha=" + sha),
    enabled: md,
    retry: false,
  });
  const html = useMemo(
    () => (data ? transformHTML(data.html, path, apiBase, flatFiles, projectId) : ""),
    [data, path, apiBase, flatFiles, projectId],
  );
  if (img) return <img className="dtabs-img" alt={basename(path)} src={blobURL(apiBase, sha, basename(path))} />;
  if (!md) return <div className="dv dv-msg">No rendered view for this file type — see Full file.</div>;
  if (error) {
    return (
      <div className="dv dv-msg">
        {error instanceof HttpError && error.status === 413
          ? "Too large to render — download to view."
          : "Could not render this version."}
      </div>
    );
  }
  if (!data) return <div className="dv dv-msg">Rendering…</div>;
  return (
    <div
      className="md dtabs-md"
      dangerouslySetInnerHTML={{ __html: html }}
      onClick={(e) => handleLinkClick(e, path, (target, hash) => {
        if (!hash) return onOpenFile(target);
        navigate(urlForPath(target, projectId, undefined, new URLSearchParams(location.search).has("full")) + hash);
      })}
    />
  );
}

function FullFile({ apiBase, sha }: { apiBase: string; sha: string }) {
  const t = useBlobText(apiBase, sha, true);
  if (t.error) return <div className="dv dv-msg">Could not load this version.</div>;
  if (!t.data) return <div className="dv dv-msg">Loading…</div>;
  if (t.data.kind !== "text")
    return <div className="dv dv-msg">{t.data.kind === "too-large" ? "Too large to show." : "Binary file."}</div>;
  return (
    <div className="dv">
      <div className="dv-body">
        {t.data.text.split("\n").map((l, i) => (
          <div key={i} className="dv-line dv-ctx">
            <span className="dv-n">{i + 1}</span>
            <span className="dv-text">{l || " "}</span>
          </div>
        ))}
      </div>
    </div>
  );
}
