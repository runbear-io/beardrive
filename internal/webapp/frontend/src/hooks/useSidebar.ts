import { useMemo } from "react";
import { useQuery } from "@tanstack/react-query";
import { getJSON } from "../api/http";
import type { CommentThread, HistoryEntry } from "../api/types";
import type { DeviceHeat } from "../components/Insights";
import { useVisitBaseline } from "../lib/visits";
import { useProjectSummary } from "./useBrowse";

// The sidebar's ambient numbers, all derived from routes the hub already
// serves. Each one is optional: a hub that cannot answer (reads off, an older
// server, a 403) leaves its slot empty rather than showing a guess. A peer's
// write must stay a one-or-two-request event for every open tab and an idle
// tab must ask for nothing (netbudget.spec.ts), so there is exactly one
// history query here, under the prefix the live-event stream invalidates, and
// "synced Xm ago" reads the tree the sidebar already holds.

const apiOf = (pid: string) => "/api/p/" + pid + "/";

// Changes since this reader's last visit, capped at what one page returns.
export const ACTIVITY_CAP = 100;
export function useSinceHistory(pid: string | undefined, enabled = true) {
  const since = useVisitBaseline(pid);
  const apiBase = pid ? apiOf(pid) : "";
  return useQuery({
    queryKey: ["history", apiBase, "since", since],
    queryFn: () =>
      getJSON<{ entries: HistoryEntry[] }>(
        apiBase + "history?n=" + ACTIVITY_CAP + "&since=" + encodeURIComponent(new Date(since).toISOString()),
      ),
    enabled: enabled && !!pid && since > 0,
    retry: false,
    staleTime: 15_000,
  });
}
export function useActivityCount(pid: string | undefined, enabled = true): number | null {
  const q = useSinceHistory(pid, enabled);
  return enabled && q.data ? (q.data.entries || []).length : null;
}

// "N devices · synced Xm ago": agent devices seen reading in the last 30 days
// (the same breakdown Insights shows) and the newest change in the tree.
export function useSyncLine(pid: string | undefined, readsEnabled: boolean) {
  const apiBase = pid ? apiOf(pid) : "";
  const devices = useQuery({
    queryKey: ["heatDevices", apiBase],
    queryFn: () => getJSON<{ devices: DeviceHeat[] }>(apiBase + "heat?by=device&days=30"),
    enabled: !!pid && readsEnabled,
    retry: false,
    staleTime: 60_000,
  });
  const since = useVisitBaseline(pid);
  const summary = useProjectSummary(apiBase, since, !!pid);
  const synced = summary?.latest_time ? Date.parse(summary.latest_time) || undefined : undefined;
  const n = devices.data?.devices?.length;
  return { devices: n || undefined, synced };
}

// Desktop only: what this Mac's sync engine says about the project, so the
// footer never reads "synced" while changes sit here unpushed (offline, a
// failing push) or while sign-out has stopped syncing. "ok" otherwise.
export type DesktopSyncState = { kind: "ok" } | { kind: "signedout" } | { kind: "paused" } | { kind: "pending"; n: number };
export function useDesktopSyncState(pid: string | undefined, enabled: boolean): DesktopSyncState {
  const status = useQuery({
    queryKey: ["desktop-status"],
    queryFn: () => getJSON<{ mounts: { project: string; server: string; paused?: boolean; pending?: number }[] }>("/api/desktop/status"),
    enabled,
    refetchInterval: 5_000,
  });
  const session = useQuery({
    queryKey: ["desktop-session"],
    queryFn: () => getJSON<{ signed_in?: boolean }>("/api/desktop/session"),
    enabled,
    refetchInterval: 15_000,
  });
  if (!enabled) return { kind: "ok" };
  if (session.data && session.data.signed_in === false) return { kind: "signedout" };
  const m = status.data?.mounts.find((x) => x.project === pid);
  if (m?.paused) return { kind: "paused" };
  if (m?.pending) return { kind: "pending", n: m.pending };
  return { kind: "ok" };
}

// Open review threads per path, for the badges on pinned files.
export function useOpenCommentCounts(apiBase: string, enabled: boolean): Map<string, number> {
  const q = useQuery({
    queryKey: ["comments", apiBase, "open"],
    queryFn: () => getJSON<{ comments: CommentThread[] }>(apiBase + "comments?status=open"),
    enabled,
    retry: false,
  });
  return useMemo(() => {
    const m = new Map<string, number>();
    for (const t of q.data?.comments || []) m.set(t.path, (m.get(t.path) || 0) + 1);
    return m;
  }, [q.data]);
}

export function agoText(ms: number, now = Date.now()): string {
  const s = Math.max(0, Math.round((now - ms) / 1000));
  if (s < 60) return "just now";
  const m = Math.round(s / 60);
  if (m < 60) return m + "m ago";
  const h = Math.round(m / 60);
  if (h < 48) return h + "h ago";
  return Math.round(h / 24) + "d ago";
}
