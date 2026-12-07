import { useEffect, useRef } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { coversProjectReceipts, recordProjectReceipt } from "../api/http";
import { fileURLFor, textQueryOptions, type BlobText } from "./useBlob";
import { applyDeltasToCachedBrowse, cancelDirLoads, hasActiveDirLoads } from "./useBrowse";
import { parseConflict } from "../lib/conflict";
import { confirmActiveSharedFile, hasActiveSharedFile } from "../lib/sharedfile";
import {
  createEventStreamController,
  createLeaderStreamCoordinator,
} from "../lib/sseReconnect";
import { commentFileKey, commentOpenKey } from "./useComments";
import type { ChangeFileDelta, HistoryEntry, RenderDoc } from "../api/types";
/* Live change notification.
   The hub streams "these paths changed" over server-sent events, so a
   teammate's edit lands in about a second — and an OPEN file updates at all,
   which it previously never did: file content has no refetch interval (see
   useBlob), so a body fetched once stayed on screen until the reader
   navigated away.

   This IS load-bearing now, which it was not when it was written. It used to
   be an accelerator on top of a 15s tree poll, a 60s heat poll and a 30s
   project-list poll, all of which would have covered for it. Those are gone
   (docs/network-efficiency-prd.md): they re-sent the whole project four times
   a minute to say nothing had changed. What remains underneath is a 5-minute
   tree refetch, which is insurance against a stream that died quietly rather
   than a second source of truth.

   ONE stream per browser, not per tab. Every tab of a project receives the
   identical fan-out, so the second tab onward used to buy nothing and cost a
   slot at both ends: a permanently in-flight request against the hub's finite
   per-instance concurrency, and one of the browser's ~6 per-origin HTTP/1.1
   sockets — six tabs wedged the whole app, streams that never finish being
   the worst possible thing to spend that pool on. So one tab holds the
   EventSource and relays each frame verbatim to the others, which handle it
   exactly as if they had read it off the wire themselves.

   Leader election is a Web Lock, held for the leader's lifetime. The browser
   hands it to the next waiter when that tab dies — including a crash or a
   force-quit, which is the case a heartbeat-and-TTL scheme gets wrong. There
   is no stale leader to detect and no timeout to tune.

   Frames published in the gap between a leader dying and its successor
   connecting are lost. That is the poll's job, as it was before any of this
   existed. Where either API is missing, every tab opens its own stream and
   behaves exactly as it did before.

   Deliberately NOT shared: /collab. Two tabs editing one document are two
   distinct CRDT peers with their own awareness state — sharing that stream
   would be wrong, not thrifty. */

type ChangeEvent = {
  type: "change" | "resync" | "presence" | "scope" | "comments";
  paths?: string[];
  more?: boolean;
  puts?: number;
  deletes?: number;
  files?: ChangeFileDelta[];
  agent?: boolean;
  device?: string;
  device_name?: string;
  receipt?: string;
  people?: { name: string; path?: string }[];
};


export function useProjectEvents(
  apiBase: string,
  enabled = true,
  // Presence rides the same stream rather than a second connection: it is the
  // same fan-out, the same permission, and one EventSource per project is
  // already one more than zero.
  onPresence?: (people: { name: string; path?: string }[]) => void,
) {
  const qc = useQueryClient();
  // Read through a ref so a caller passing an inline arrow does not tear the
  // stream down and rebuild it on every render.
  const onPresenceRef = useRef(onPresence);
  onPresenceRef.current = onPresence;

  useEffect(() => {
    if (!enabled || typeof EventSource === "undefined") return;

  /* What a change frame actually invalidates, and what it does not.

     HEAT IS NOT IN HERE. Heat is READ telemetry — it moves when somebody
     opens a file, which no write can tell us — so refreshing it on every
     write re-sent the whole map (133 KB on a real project) to say exactly
     what it said before. The surfaces that show it refresh it when they open
     (Browser.tsx) and it carries its own staleTime.

     HISTORY IS. It is genuinely derived from the same journal, and it costs
     nothing when no history view is mounted: invalidateQueries refetches
     ACTIVE queries and only marks inactive ones stale.

     PER-DIRECTORY AND SUMMARY CACHES ARE PATCHED IN PLACE, WITH DELAYED REVALIDATION.
     A sync push or a multi-file agent run announces itself as a burst of frames.
     Small complete deltas patch cached /dir pages and /summary in place; larger
     bursts coalesce before revalidating active queries.

     Per-path bodies are NOT delayed: an open file updating is the thing a
     reader actually notices, and one body is small. */
    const COALESCE_MS = 2_000;
    // Exceeds the hub's 10s snapshot TTL when an older hub sends a frame with no receipt.
    const UNFENCED_BROWSE_MS = 10_500;
    let coalesce: number | null = null;
    let historyCoalesce: number | null = null;
    let unfencedBrowseTimer: number | null = null;
    let lastUnfencedDeltaAt = 0;
    let cancelBrowseInFlight = false;
    let cancelBrowseAllFenced = true;
    const cancelRequiredReceipts = new Set<string>();
    const pendingCancelDeltas: ChangeFileDelta[] = [];
    const hasLoadedBrowse = () =>
      qc.getQueryCache().findAll({ queryKey: ["dir", apiBase] }).some((q) => q.state.data !== undefined) ||
      qc.getQueryCache().findAll({ queryKey: ["summary", apiBase] }).some((q) => q.state.data !== undefined);
    const isBrowseFetching = () =>
      hasActiveDirLoads(qc, apiBase) ||
      qc.getQueryCache().findAll({ queryKey: ["dir", apiBase] }).some((q) => q.state.fetchStatus === "fetching") ||
      qc.getQueryCache().findAll({ queryKey: ["summary", apiBase] }).some((q) => q.state.fetchStatus === "fetching");
    const invalidateBrowseNow = () => {
      cancelDirLoads(qc, apiBase);
      void qc.invalidateQueries({ queryKey: ["dir", apiBase] });
      void qc.invalidateQueries({ queryKey: ["summary", apiBase] });
      void qc.invalidateQueries({ queryKey: ["resolveStat", apiBase] });
      void qc.invalidateQueries({ queryKey: ["insights", apiBase] });
    };
    const scheduleUnfencedBrowseRefetch = () => {
      if (done) return;
      if (unfencedBrowseTimer) window.clearTimeout(unfencedBrowseTimer);
      const elapsed = lastUnfencedDeltaAt ? Math.max(0, Date.now() - lastUnfencedDeltaAt) : 0;
      const delay = Math.max(250, UNFENCED_BROWSE_MS - elapsed);
      unfencedBrowseTimer = window.setTimeout(() => {
        unfencedBrowseTimer = null;
        invalidateBrowseNow();
      }, delay);
    };
    const invalidateBrowseRespectingFence = () => {
      const loaded = hasLoadedBrowse();
      const windowClear =
        lastUnfencedDeltaAt === 0 ||
        Date.now() - lastUnfencedDeltaAt >= UNFENCED_BROWSE_MS;
      if (windowClear) {
        if (unfencedBrowseTimer) {
          window.clearTimeout(unfencedBrowseTimer);
          unfencedBrowseTimer = null;
        }
        invalidateBrowseNow();
        return;
      }
      if (!loaded) {
        invalidateBrowseNow();
      }
      scheduleUnfencedBrowseRefetch();
    };
    const skipEditRailPaths = new Set<string>();
    const invalidateHistory = (skipEditRailPath?: string) => {
      if (skipEditRailPath) skipEditRailPaths.add(skipEditRailPath);
      else skipEditRailPaths.clear();
      if (historyCoalesce) return;
      historyCoalesce = window.setTimeout(() => {
        historyCoalesce = null;
        const skipped = new Set(skipEditRailPaths);
        skipEditRailPaths.clear();
        // A change frame describes the current tree, not a journal entry:
        // no seq, and sometimes no actor. Refetch instead of inventing an
        // anonymous activity row that can survive beside the real entry.
        qc.invalidateQueries({
          predicate: (q) =>
            q.queryKey[0] === "history" &&
            q.queryKey[1] === apiBase &&
            !(q.queryKey[2] === "edit-rail" && skipped.has(String(q.queryKey[3] ?? ""))),
        });
        qc.invalidateQueries({ queryKey: ["history-summary", apiBase] });
        qc.invalidateQueries({ queryKey: ["insights", apiBase] });
        qc.invalidateQueries({ queryKey: ["emptied", apiBase] });
      }, COALESCE_MS);
    };
    const patchEditRailHistory = (d: ChangeFileDelta) => {
      if (!d.sha || d.op !== "put") return;
      const key = ["history", apiBase, "edit-rail", d.path] as const;
      qc.setQueryData<{ entries: HistoryEntry[] }>(key, (old) => {
        if (!old?.entries) return old;
        if (old.entries[0]?.blob === d.sha) return old;
        const entry: HistoryEntry = {
          time: d.time || new Date().toISOString(),
          kind: old.entries.length > 0 ? "edit" : "add",
          path: d.path,
          size: d.size,
          blob: d.sha,
          user: d.user,
          user_name: d.user_name,
          author: d.author,
          device: { name: d.device },
          seq: d.seq,
        };
        return { ...old, entries: [entry, ...old.entries] };
      });
    };
    const invalidateProject = () => {
      if (coalesce) return;
      coalesce = window.setTimeout(() => {
        coalesce = null;
        invalidateBrowseRespectingFence();
        qc.invalidateQueries({ queryKey: ["history", apiBase] });
        qc.invalidateQueries({ queryKey: ["history-summary", apiBase] });
        qc.invalidateQueries({ queryKey: ["homeHistory", apiBase] });
        // Mounted only on the Insights view, so other pages pay nothing.
        qc.invalidateQueries({ queryKey: ["emptied", apiBase] });
      }, COALESCE_MS);
    };
    // One frame, from the socket this tab owns or from the tab that owns it.
    // Identical either way — which is the point, and why the relay ships the
    // raw `data` string rather than anything it has already interpreted.
    const handle = (data: string) => {
      let ev: ChangeEvent;
      try {
        ev = JSON.parse(data);
      } catch {
        return; // a frame we can't read is not a reason to tear the stream down
      }
      // Presence is not a file change: it invalidates nothing.
      if (ev.type === "presence") {
        onPresenceRef.current?.(ev.people ?? []);
        return;
      }
      /* Scope moved: someone changed this project's permissions or a folder
         rule. Nothing was written, so this must NOT take the generic path
         below — that dispatches "a peer wrote your file" at an open editor,
         and no peer wrote anything.

         What it does change is what this account can SEE, so the listing and
         the permission views are genuinely stale. Bodies go too: a file that
         just became invisible should stop rendering rather than sit there
         from cache. The frame deliberately carries no prefix (see
         publishScope) — the hub answers per reader, so the honest move is to
         re-ask rather than guess which subtree moved. */
      // Somebody commented: the file is untouched, so this is not a change
      // an open editor should hear about — only the comment lists refetch.
      if (ev.type === "comments") {
        if (ev.paths?.length && !ev.more) {
          for (const p of ev.paths) {
            qc.invalidateQueries({ queryKey: commentFileKey(apiBase, p) });
          }
          qc.invalidateQueries({ queryKey: commentOpenKey(apiBase) });
        } else {
          qc.invalidateQueries({ queryKey: ["comments", apiBase] });
        }
        return;
      }
      if (ev.type === "scope") {
        pendingCancelDeltas.length = 0;
        if (lastUnfencedDeltaAt > 0 && Date.now() - lastUnfencedDeltaAt < UNFENCED_BROWSE_MS) {
          scheduleUnfencedBrowseRefetch();
        }
        invalidateBrowseNow();
        qc.invalidateQueries({ queryKey: ["emptied", apiBase] });
        // These two are keyed on the project id, not apiBase (useHub.ts), and
        // they are small and usually unmounted — invalidateQueries only marks
        // an inactive query stale — so the bare prefix is the cheap, correct
        // key rather than a second way to spell the project.
        qc.invalidateQueries({ queryKey: ["folders"] });
        qc.invalidateQueries({ queryKey: ["permissions"] });
        qc.invalidateQueries({ queryKey: ["render", apiBase] });
        qc.invalidateQueries({ queryKey: ["text"] });
        // History pages list paths and actors: after a scope change they may
        // name content this reader can no longer see.
        qc.invalidateQueries({ queryKey: ["history", apiBase] });
        qc.invalidateQueries({ queryKey: ["history-summary", apiBase] });
        qc.invalidateQueries({ queryKey: ["homeHistory", apiBase] });
        return;
      }
      // An open editor must know a peer wrote its file, but must NOT be
      // re-seeded from the server: that would reset the buffer under the
      // typist's cursor. It listens for this and shows a banner instead.
      // A DOM event rather than a prop chain — the editor is several levels
      // down and this is the only thing it needs from up here.
      window.dispatchEvent(
        new CustomEvent("bdrive:changed", { detail: ev.paths ?? [] }),
      );
      const recordedReceipts = ev.receipt ? recordProjectReceipt(apiBase, ev.receipt) : [];
      const hasValidReceipt = recordedReceipts.length > 0;
      const changes = (ev.puts || 0) + (ev.deletes || 0);
      const loadedBrowse = hasLoadedBrowse();
      const browseFetching = isBrowseFetching();
      const canPatchBrowse = ev.type === "change" && !ev.more && changes > 0 && !!ev.files?.length && loadedBrowse;
      const cancelAndReplayBrowse = (
        deltas: ChangeFileDelta[],
        fenced: boolean,
        receipts: string[],
      ) => {
        if (!cancelBrowseInFlight) {
          cancelBrowseAllFenced = true;
          cancelRequiredReceipts.clear();
        }
        if (deltas.length) pendingCancelDeltas.push(...deltas);
        if (fenced) {
          for (const tok of receipts) cancelRequiredReceipts.add(tok);
        } else {
          cancelBrowseAllFenced = false;
        }
        if (cancelBrowseInFlight) return;
        cancelBrowseInFlight = true;
        cancelDirLoads(qc, apiBase);
        void Promise.all([
          qc.cancelQueries({ queryKey: ["dir", apiBase] }),
          qc.cancelQueries({ queryKey: ["summary", apiBase] }),
        ]).then(() => {
          cancelBrowseInFlight = false;
          const batch = pendingCancelDeltas.splice(0);
          const required = new Set(cancelRequiredReceipts);
          const allFenced = cancelBrowseAllFenced;
          cancelRequiredReceipts.clear();
          cancelBrowseAllFenced = true;
          if (done) return;
          const unfencedWindowClear =
            lastUnfencedDeltaAt === 0 || Date.now() - lastUnfencedDeltaAt >= UNFENCED_BROWSE_MS;
          if (batch.length) {
            applyDeltasToCachedBrowse(qc, apiBase, batch);
          }
          if (allFenced && unfencedWindowClear && (required.size === 0 || coversProjectReceipts(apiBase, required))) {
            if (unfencedBrowseTimer) {
              window.clearTimeout(unfencedBrowseTimer);
              unfencedBrowseTimer = null;
            }
            void qc.invalidateQueries({ queryKey: ["dir", apiBase] });
            void qc.invalidateQueries({ queryKey: ["summary", apiBase] });
            return;
          }
          if (!lastUnfencedDeltaAt) lastUnfencedDeltaAt = Date.now();
          scheduleUnfencedBrowseRefetch();
        });
      };
      const deltaByPath = new Map<string, ChangeFileDelta>();
      if (ev.type === "change" && !ev.more && ev.files?.length) {
        for (const d of ev.files) deltaByPath.set(d.path, d);
      }
      if (canPatchBrowse) {
        const deltas = ev.files!;
        if (!hasValidReceipt) {
          lastUnfencedDeltaAt = Date.now();
          if (unfencedBrowseTimer) scheduleUnfencedBrowseRefetch();
        }
        const { staleDirKeys, staleSummaryKeys } = applyDeltasToCachedBrowse(qc, apiBase, deltas);
        if (hasValidReceipt) {
          for (const key of staleDirKeys) void qc.invalidateQueries({ queryKey: key, exact: true });
          for (const key of staleSummaryKeys) void qc.invalidateQueries({ queryKey: key, exact: true });
        } else if (staleDirKeys.length || staleSummaryKeys.length) {
          scheduleUnfencedBrowseRefetch();
        }
        qc.invalidateQueries({
          predicate: (q) => {
            if (q.queryKey[0] !== "resolveStat" || q.queryKey[1] !== apiBase) return false;
            const target = String(q.queryKey[2] ?? "");
            if (!target) return false;
            const prefix = target + "/";
            return deltas.some(
              (d) =>
                d.path === target ||
                d.path.startsWith(prefix) ||
                parseConflict(d.path)?.original === target,
            );
          },
        });
        if (browseFetching || cancelBrowseInFlight) {
          cancelAndReplayBrowse(deltas, hasValidReceipt, recordedReceipts);
        }
      } else {
        cancelDirLoads(qc, apiBase);
        if (ev.type === "change" && !hasValidReceipt) {
          lastUnfencedDeltaAt = Date.now();
          if (!loadedBrowse || unfencedBrowseTimer) scheduleUnfencedBrowseRefetch();
        }
        const inUnfencedWindow =
          loadedBrowse && lastUnfencedDeltaAt > 0 && Date.now() - lastUnfencedDeltaAt < UNFENCED_BROWSE_MS;
        if (inUnfencedWindow && (browseFetching || cancelBrowseInFlight)) {
          cancelAndReplayBrowse([], false, []);
        }
        invalidateProject();
      }
      // "resync" means frames were dropped and what was missed is unknowable,
      // and "more" means the frame was truncated. Either way the only honest
      // move is to drop every cached body rather than guess at a path list.
      if (ev.type === "resync" || ev.more || !ev.paths?.length) {
        if (ev.type === "resync") qc.invalidateQueries({ queryKey: ["comments", apiBase] });
        if (canPatchBrowse) invalidateHistory();
        qc.invalidateQueries({ queryKey: ["render", apiBase] });
        qc.invalidateQueries({ queryKey: ["text"] });
        return;
      }
      for (const p of ev.paths) {
        const delta = deltaByPath.get(p);
        if (delta?.op === "put" && delta.sha && hasActiveSharedFile(apiBase, p)) {
          const sha = delta.sha;
          void confirmActiveSharedFile(apiBase, p, sha).then((res) => {
            if (done) return;
            const url = fileURLFor(apiBase, p);
            if (res.matched) {
              const textKey = textQueryOptions(url).queryKey;
              const prevText = qc.getQueryData(textKey);
              const shaChanged = prevText?.kind !== "text" || prevText.sha !== sha;
              const nextText: BlobText = { kind: "text", text: res.text, sha };
              qc.setQueryData(textKey, nextText);
              patchEditRailHistory(delta);
              if (canPatchBrowse) invalidateHistory(p);
              const renderDoc = qc.getQueryData<RenderDoc>(["render", apiBase, p, ""]);
              if (shaChanged && renderDoc?.sha !== sha) {
                void qc.invalidateQueries({ queryKey: ["render", apiBase, p] });
              }
              return;
            }
            if (res.stale) return;
            if (canPatchBrowse) invalidateHistory();
            void qc.invalidateQueries({ queryKey: ["render", apiBase, p] });
            void qc.invalidateQueries({ queryKey: ["text", url] });
          });
          continue;
        }
        const url = fileURLFor(apiBase, p);
        const putSha = delta?.op === "put" ? delta.sha : undefined;
        if (canPatchBrowse) invalidateHistory();
        if (!putSha) {
          qc.invalidateQueries({ queryKey: ["render", apiBase, p] });
          qc.invalidateQueries({ queryKey: ["text", url] });
        } else {
          const renderDoc = qc.getQueryData<RenderDoc>(["render", apiBase, p, ""]);
          if (renderDoc?.sha !== putSha) {
            qc.invalidateQueries({ queryKey: ["render", apiBase, p] });
          }
          const prevText = qc.getQueryData(textQueryOptions(url).queryKey);
          if (prevText?.kind !== "text" || prevText.sha !== putSha) {
            qc.invalidateQueries({ queryKey: ["text", url] });
          }
        }
      }
      const changedSet = new Set(ev.paths);
      qc.invalidateQueries({
        predicate: (q) => {
          if (q.queryKey[0] !== "render" || q.queryKey[1] !== apiBase) return false;
          const docPath = typeof q.queryKey[2] === "string" ? q.queryKey[2] : "";
          if (!docPath || changedSet.has(docPath)) return false;
          const doc = q.state.data as RenderDoc | undefined;
          if (!doc) return false;
          return Object.keys(doc.wikilinks ?? {}).length > 0 || (doc.html ?? "").includes('href="wiki:');
        },
      });
    };

    // Scoped to the project: tabs on different projects share nothing, and
    // two hubs open in one browser never cross.
    let done = false;
    const key = `bdrive:events:${apiBase}`;
    const hasBC = typeof BroadcastChannel !== "undefined";
    const chan: BroadcastChannel | null =
      hasBC && navigator.locks ? new BroadcastChannel(key) : null;
    if (chan) {
      chan.onmessage = (e: MessageEvent<string>) => handle(e.data);
    }

    const controller = createEventStreamController({
      create: () => new EventSource(apiBase + "events?cursor=1"),
      closedState: typeof EventSource !== "undefined" ? EventSource.CLOSED : 2,
      onResync: () => {
        const frame = JSON.stringify({ type: "resync" });
        chan?.postMessage(frame);
        handle(frame);
      },
      onFrame: (raw) => {
        // Followers first: a tab that is mid-render should not delay the
        // others. BroadcastChannel never echoes to its own sender, so the
        // leader still has to handle the frame itself.
        chan?.postMessage(raw);
        handle(raw);
      },
    });

    const coordinator = createLeaderStreamCoordinator({
      key,
      controller,
      onLocalResync: () => handle(JSON.stringify({ type: "resync" })),
      locks: navigator.locks,
      hasBroadcastChannel: hasBC,
    });

    const clearTimers = () => {
      if (coalesce) window.clearTimeout(coalesce);
      if (historyCoalesce) window.clearTimeout(historyCoalesce);
      if (unfencedBrowseTimer) window.clearTimeout(unfencedBrowseTimer);
      coalesce = historyCoalesce = unfencedBrowseTimer = null;
    };
    const cleanup = () => {
      done = true;
      clearTimers();
      coordinator.stop();
      chan?.close();
    };
    const onPageHide = (e: PageTransitionEvent) => {
      if (e.persisted) {
        clearTimers();
        coordinator.onPageHide(true);
      } else {
        cleanup();
      }
    };
    const onPageShow = (e: PageTransitionEvent) => {
      if (e.persisted) coordinator.onPageShow(true);
    };
    const onOnline = () => coordinator.onOnline();
    window.addEventListener("pagehide", onPageHide);
    window.addEventListener("pageshow", onPageShow);
    window.addEventListener("online", onOnline);
    coordinator.start();

    return () => {
      window.removeEventListener("pagehide", onPageHide);
      window.removeEventListener("pageshow", onPageShow);
      window.removeEventListener("online", onOnline);
      cleanup();
    };
  }, [apiBase, enabled, qc]);
}
