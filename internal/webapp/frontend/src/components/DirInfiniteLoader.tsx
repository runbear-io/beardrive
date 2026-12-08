import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { useInfiniteQuery, useQueryClient, type InfiniteData } from "@tanstack/react-query";
import { getJSON } from "../api/http";
import {
  buildDirRequest,
  type DirLoadMode,
  type DirSystemMode,
} from "../api/bootRequests";
import type { DirPage } from "../api/types";
import { flattenDirPages, type TreeOrder } from "../lib/treeview";

export interface DirSlotSnapshot {
  key: string;
  prefix: string;
  system: DirSystemMode;
  mode: DirLoadMode;
  page: DirPage | undefined;
  hasNextPage: boolean;
  isFetchingNextPage: boolean;
  isLoading: boolean;
  isPlaceholderPromoting: boolean;
  fetchNextPage: () => Promise<unknown>;
}

export function dirSlotKey(prefix: string, system: DirSystemMode): string {
  return (system === "only" ? "sys:" : "") + prefix;
}

export function DirInfiniteLoader(props: {
  apiBase: string;
  prefix: string;
  sort: TreeOrder;
  system?: DirSystemMode;
  foldConflicts?: boolean;
  mode: DirLoadMode;
  enabled: boolean;
  onReport: (slotKey: string, token: symbol, snap: DirSlotSnapshot) => void;
  onRemove: (slotKey: string, token: symbol) => void;
}) {
  const {
    apiBase,
    prefix,
    sort,
    system = "exclude",
    foldConflicts = true,
    mode,
    enabled,
    onReport,
    onRemove,
  } = props;
  const qc = useQueryClient();
  const req = buildDirRequest(apiBase, prefix, sort, { system, foldConflicts, mode });
  const slotKey = dirSlotKey(prefix, system);

  const q = useInfiniteQuery<DirPage, Error, InfiniteData<DirPage>, readonly unknown[], string | undefined>({
    queryKey: req.queryKey,
    initialPageParam: undefined,
    queryFn: ({ pageParam, signal }) => {
      const url = buildDirRequest(apiBase, prefix, sort, {
        system,
        foldConflicts,
        mode,
        cursor: pageParam,
      }).url;
      return getJSON<DirPage>(url, signal);
    },
    getNextPageParam: (last) => (last.has_more && last.next_cursor ? last.next_cursor : undefined),
    enabled: enabled && !!apiBase,
    staleTime: 60_000,
    refetchInterval: 300_000,
    refetchIntervalInBackground: false,
    placeholderData: (prev) => {
      if (prev) return prev;
      if (mode === "full" && system === "exclude") {
        const previewKey = buildDirRequest(apiBase, prefix, sort, {
          system,
          foldConflicts,
          mode: "preview",
        }).queryKey;
        const preview = qc.getQueryData<InfiniteData<DirPage, string | undefined>>(previewKey);
        if (preview) return preview;
      }
      return undefined;
    },
  });

  const page = useMemo(() => flattenDirPages(q.data?.pages), [q.data]);
  const fetchNextPageRef = useRef(q.fetchNextPage);
  fetchNextPageRef.current = q.fetchNextPage;
  const stableFetchNext = useCallback(() => fetchNextPageRef.current(), []);

  const snap = useMemo<DirSlotSnapshot>(
    () => ({
      key: slotKey,
      prefix,
      system,
      mode,
      page,
      hasNextPage: !!q.hasNextPage,
      isFetchingNextPage: q.isFetchingNextPage,
      isLoading: q.isLoading,
      isPlaceholderPromoting: mode === "full" && q.isPlaceholderData && q.isFetching,
      fetchNextPage: stableFetchNext,
    }),
    [
      slotKey,
      prefix,
      system,
      mode,
      page,
      q.hasNextPage,
      q.isFetchingNextPage,
      q.isLoading,
      q.isPlaceholderData,
      q.isFetching,
      stableFetchNext,
    ],
  );

  const tokenRef = useRef<symbol | null>(null);
  const latestSnapRef = useRef(snap);
  latestSnapRef.current = snap;

  // Safe under React 19 StrictMode: cleanup removes only its own mount token.
  useEffect(() => {
    const tok = Symbol();
    tokenRef.current = tok;
    onReport(slotKey, tok, latestSnapRef.current);
    return () => {
      if (tokenRef.current === tok) tokenRef.current = null;
      onRemove(slotKey, tok);
    };
  }, [slotKey, onReport, onRemove]);

  useEffect(() => {
    if (tokenRef.current) onReport(slotKey, tokenRef.current, snap);
  }, [slotKey, snap, onReport]);

  return null;
}

export function useDirTreeRegistry() {
  const entriesRef = useRef(new Map<string, { token: symbol; snap: DirSlotSnapshot }>());
  const [slots, setSlots] = useState<ReadonlyMap<string, DirSlotSnapshot>>(() => new Map());

  const onReport = useCallback((slotKey: string, token: symbol, snap: DirSlotSnapshot) => {
    const cur = entriesRef.current.get(slotKey);
    if (
      cur &&
      cur.token === token &&
      cur.snap.page === snap.page &&
      cur.snap.mode === snap.mode &&
      cur.snap.hasNextPage === snap.hasNextPage &&
      cur.snap.isFetchingNextPage === snap.isFetchingNextPage &&
      cur.snap.isLoading === snap.isLoading &&
      cur.snap.isPlaceholderPromoting === snap.isPlaceholderPromoting
    ) {
      return;
    }
    entriesRef.current.set(slotKey, { token, snap });
    const next = new Map<string, DirSlotSnapshot>();
    for (const [k, v] of entriesRef.current) next.set(k, v.snap);
    setSlots(next);
  }, []);

  const onRemove = useCallback((slotKey: string, token: symbol) => {
    const cur = entriesRef.current.get(slotKey);
    if (!cur || cur.token !== token) return;
    entriesRef.current.delete(slotKey);
    const next = new Map<string, DirSlotSnapshot>();
    for (const [k, v] of entriesRef.current) next.set(k, v.snap);
    setSlots(next);
  }, []);

  return { slots, onReport, onRemove };
}
