import { useCallback, useEffect, useState } from "react";
import { keepPreviousData, useQuery } from "@tanstack/react-query";
import { getJSON } from "../api/http";
import type { SearchResult } from "../api/types";

export const SEARCH_DEBOUNCE_MS = 120;

export function useSearch(opts: {
  scope: "sidebar" | "palette";
  apiBase: string;
  query: string;
  buildUrl: (debouncedQuery: string) => string;
  enabled: boolean;
  debounceMs?: number;
}) {
  const { scope, apiBase, query, buildUrl, enabled, debounceMs = SEARCH_DEBOUNCE_MS } = opts;
  const trimmed = query.trim();
  const [debounced, setDebounced] = useState(trimmed);

  useEffect(() => {
    if (!enabled || !trimmed) {
      setDebounced(trimmed);
      return;
    }
    const timer = window.setTimeout(() => setDebounced(trimmed), debounceMs);
    return () => window.clearTimeout(timer);
  }, [trimmed, enabled, debounceMs]);

  const flush = useCallback(() => {
    setDebounced(trimmed);
  }, [trimmed]);

  const activeQuery = enabled && trimmed ? debounced : "";
  const url = activeQuery ? buildUrl(activeQuery) : "";

  const q = useQuery({
    queryKey: ["search", scope, apiBase, url],
    queryFn: ({ signal }) => getJSON<SearchResult>(url, signal),
    enabled: enabled && !!apiBase && !!activeQuery,
    placeholderData: keepPreviousData,
    staleTime: 10_000,
  });

  return {
    ...q,
    debouncedQuery: activeQuery,
    flush,
    isExactMatch: !!q.data && q.data.query === trimmed,
  };
}
