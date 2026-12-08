import { useEffect, useRef } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { recordProjectReceipt } from "../api/http";
import { fileURLFor, textQueryOptions, type BlobText } from "./useBlob";
import { affectedDirPrefixes } from "./useBrowse";
import { parseConflict } from "../lib/conflict";
import { isSystemName, parentOf } from "../lib/treeview";
import { confirmActiveSharedFile, hasActiveSharedFile } from "../lib/sharedfile";
import {
  createEventStreamController,
  createLeaderStreamCoordinator,
} from "../lib/sseReconnect";
import { commentFileKey, commentOpenKey } from "./useComments";
import type { ChangeFileDelta, HistoryEntry, RenderDoc, SummaryResult } from "../api/types";

/* Live change notification via SSE (leader-elected per browser tab group).
   Uses path-scoped Leading (0ms) + Trailing (2s) invalidation instead of
   patching partial cached pages client-side. */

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

const COALESCE_MS = 2_000;

export function isBenignRootPut(deltas: readonly ChangeFileDelta[] | undefined, more?: boolean): boolean {
  if (more || !deltas || deltas.length === 0) return false;
  return deltas.every(
    (d) =>
      d.op === "put" &&
      parentOf(d.path) === "" &&
      !isSystemName(d.path) &&
      !parseConflict(d.path),
  );
}

export function useProjectEvents(
  apiBase: string,
  enabled = true,
  onPresence?: (people: { name: string; path?: string }[]) => void,
) {
  const qc = useQueryClient();
  const onPresenceRef = useRef(onPresence);
  onPresenceRef.current = onPresence;

  useEffect(() => {
    if (!enabled || typeof EventSource === "undefined") return;

    let done = false;
    let historyCoalesce: number | null = null;
    let trailingTimer: number | null = null;
    let trailingDirty = false;
    let trailingAllDirs = false;
    let trailingNeedSummary = false;
    const trailingPrefixes = new Set<string>();
    const trailingPaths = new Set<string>();
    const skipEditRailPaths = new Set<string>();

    const bumpSummaryLatestTime = (deltas: readonly ChangeFileDelta[]) => {
      let maxTime = "";
      for (const d of deltas) {
        if (d.time && d.time > maxTime) maxTime = d.time;
      }
      if (!maxTime) return;
      qc.setQueriesData<SummaryResult>({ queryKey: ["summary", apiBase] }, (old) =>
        old && (!old.latest_time || maxTime > old.latest_time) ? { ...old, latest_time: maxTime } : old,
      );
    };

    const invalidateInsights = () => {
      void qc.invalidateQueries({ queryKey: ["insights", apiBase, "full"] });
      void qc.invalidateQueries({ queryKey: ["insights", apiBase, "drill"] });
      void qc.invalidateQueries({ queryKey: ["insights", apiBase, "home"], refetchType: "none" });
    };

    const flushBrowseInvalidation = (
      prefixes: ReadonlySet<string>,
      paths: readonly string[],
      allDirs: boolean,
      needSummary: boolean,
      benignDeltas?: readonly ChangeFileDelta[],
    ) => {
      if (allDirs || prefixes.size === 0) {
        void qc.invalidateQueries({ queryKey: ["dir", apiBase] });
      } else {
        void qc.invalidateQueries({
          predicate: (q) =>
            q.queryKey[0] === "dir" &&
            q.queryKey[1] === apiBase &&
            typeof q.queryKey[2] === "string" &&
            prefixes.has(q.queryKey[2]),
        });
      }

      if (allDirs || paths.length === 0) {
        void qc.invalidateQueries({ queryKey: ["resolveStat", apiBase] });
      } else {
        void qc.invalidateQueries({
          predicate: (q) => {
            if (q.queryKey[0] !== "resolveStat" || q.queryKey[1] !== apiBase) return false;
            const target = String(q.queryKey[2] ?? "");
            if (!target) return false;
            const targetPrefix = target + "/";
            return paths.some(
              (p) =>
                p === target ||
                p.startsWith(targetPrefix) ||
                parseConflict(p)?.original === target,
            );
          },
        });
      }

      if (needSummary) {
        void qc.invalidateQueries({ queryKey: ["summary", apiBase] });
      } else if (benignDeltas?.length) {
        bumpSummaryLatestTime(benignDeltas);
      }
      void qc.invalidateQueries({ queryKey: ["pathLiveness", apiBase] });
      void qc.invalidateQueries({ queryKey: ["search"], refetchType: "active" });
      invalidateInsights();
    };

    const scheduleBrowse = (
      paths: readonly string[],
      allDirs: boolean,
      needSummary: boolean,
      benignDeltas?: readonly ChangeFileDelta[],
    ) => {
      const prefixes = affectedDirPrefixes(paths);
      if (trailingTimer === null) {
        // Leading edge (0ms): invalidate immediately so UI feels live.
        flushBrowseInvalidation(prefixes, paths, allDirs, needSummary, benignDeltas);
        trailingDirty = false;
        trailingTimer = window.setTimeout(() => {
          trailingTimer = null;
          if (!trailingDirty || done) return;
          const pfx = new Set(trailingPrefixes);
          const pts = [...trailingPaths];
          const all = trailingAllDirs;
          const sum = trailingNeedSummary;
          trailingDirty = false;
          trailingAllDirs = false;
          trailingNeedSummary = false;
          trailingPrefixes.clear();
          trailingPaths.clear();
          flushBrowseInvalidation(pfx, pts, all, sum);
        }, COALESCE_MS);
        return;
      }

      // Within COALESCE_MS: fold into the trailing flush instead of storming refetches.
      trailingDirty = true;
      if (allDirs || prefixes.size === 0) trailingAllDirs = true;
      for (const pfx of prefixes) trailingPrefixes.add(pfx);
      for (const p of paths) trailingPaths.add(p);
      if (needSummary) trailingNeedSummary = true;
      else if (benignDeltas?.length) bumpSummaryLatestTime(benignDeltas);
    };

    const invalidateHistory = (skipEditRailPath?: string, includeHome = false) => {
      if (skipEditRailPath) skipEditRailPaths.add(skipEditRailPath);
      else skipEditRailPaths.clear();
      if (historyCoalesce) return;
      historyCoalesce = window.setTimeout(() => {
        historyCoalesce = null;
        const skipped = new Set(skipEditRailPaths);
        skipEditRailPaths.clear();
        qc.invalidateQueries({
          predicate: (q) =>
            q.queryKey[0] === "history" &&
            q.queryKey[1] === apiBase &&
            !(q.queryKey[2] === "edit-rail" && skipped.has(String(q.queryKey[3] ?? ""))),
        });
        qc.invalidateQueries({ queryKey: ["history-summary", apiBase] });
        if (includeHome) qc.invalidateQueries({ queryKey: ["homeHistory", apiBase] });
        qc.invalidateQueries({ queryKey: ["emptied", apiBase], refetchType: "none" });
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

    const handle = (data: string) => {
      let ev: ChangeEvent;
      try {
        ev = JSON.parse(data);
      } catch {
        return;
      }
      if (ev.type === "presence") {
        onPresenceRef.current?.(ev.people ?? []);
        return;
      }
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
        trailingDirty = false;
        trailingAllDirs = false;
        trailingNeedSummary = false;
        trailingPrefixes.clear();
        trailingPaths.clear();
        flushBrowseInvalidation(new Set(), [], true, true);
        qc.invalidateQueries({ queryKey: ["emptied", apiBase], refetchType: "none" });
        qc.invalidateQueries({ queryKey: ["folders"] });
        qc.invalidateQueries({ queryKey: ["permissions"] });
        qc.invalidateQueries({ queryKey: ["render", apiBase] });
        qc.invalidateQueries({ queryKey: ["text"] });
        qc.invalidateQueries({ queryKey: ["history", apiBase] });
        qc.invalidateQueries({ queryKey: ["history-summary", apiBase] });
        qc.invalidateQueries({ queryKey: ["homeHistory", apiBase] });
        return;
      }

      window.dispatchEvent(new CustomEvent("bdrive:changed", { detail: ev.paths ?? [] }));
      if (ev.receipt) recordProjectReceipt(apiBase, ev.receipt);

      const deltaByPath = new Map<string, ChangeFileDelta>();
      if (ev.type === "change" && !ev.more && ev.files?.length) {
        for (const d of ev.files) deltaByPath.set(d.path, d);
      }
      const eventPaths = ev.paths?.length ? ev.paths : (ev.files?.map((d) => d.path) ?? []);
      const allDirs = ev.type === "resync" || !!ev.more || eventPaths.length === 0;
      const benign = ev.type === "change" && isBenignRootPut(ev.files, ev.more);
      const hasEmptySummary = qc
        .getQueryCache()
        .findAll({ queryKey: ["summary", apiBase] })
        .some((q) => (q.state.data as SummaryResult | undefined)?.file_count === 0);
      const needSummary = !benign || hasEmptySummary;

      scheduleBrowse(eventPaths, allDirs, needSummary, benign && !hasEmptySummary ? ev.files : undefined);

      if (ev.type === "resync" || ev.more || !ev.paths?.length) {
        if (ev.type === "resync") qc.invalidateQueries({ queryKey: ["comments", apiBase] });
        invalidateHistory(undefined, ev.type === "resync");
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
              invalidateHistory(p, false);
              const renderDoc = qc.getQueryData<RenderDoc>(["render", apiBase, p, ""]);
              if (shaChanged && renderDoc?.sha !== sha) {
                void qc.invalidateQueries({ queryKey: ["render", apiBase, p] });
              }
              return;
            }
            if (res.stale) return;
            invalidateHistory(undefined, false);
            void qc.invalidateQueries({ queryKey: ["render", apiBase, p] });
            void qc.invalidateQueries({ queryKey: ["text", url] });
          });
          continue;
        }
        const url = fileURLFor(apiBase, p);
        const putSha = delta?.op === "put" ? delta.sha : undefined;
        invalidateHistory(undefined, false);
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
      if (historyCoalesce) window.clearTimeout(historyCoalesce);
      if (trailingTimer) window.clearTimeout(trailingTimer);
      historyCoalesce = trailingTimer = null;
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
