import { useQuery, useQueryClient } from "@tanstack/react-query";
import { api, getJSON, postJSON } from "../api/http";
import type { CommentAnchor, CommentThread } from "../api/types";

export function commentFileKey(apiBase: string, path: string) {
  return ["comments", apiBase, "file", path] as const;
}

export function commentOpenKey(apiBase: string) {
  return ["comments", apiBase, "open"] as const;
}

// Every thread on one file, open and resolved: the panel filters, and the
// count on the toolbar button is the open ones. The change stream refetches
// it when anyone comments (useProjectEvents); the poll is the floor under
// that, as it is for the tree.
// pollMs: re-ask on a timer. The Mac app's panel sets it while open, since
// nothing else would notice its hub dropping (or coming back) after the
// list loaded; a failed re-ask keeps the cached threads and sets `error`.
export function useComments(apiBase: string, path: string, enabled: boolean, pollMs: number | false = false) {
  return useQuery({
    refetchInterval: pollMs,
    queryKey: commentFileKey(apiBase, path),
    queryFn: () =>
      getJSON<{ comments: CommentThread[] }>(
        apiBase + "comments?status=all&path=" + encodeURIComponent(path),
      ),
    enabled: enabled && !!path,
    select: (d) => d.comments || [],
  });
}

export function useCommentActions(apiBase: string) {
  const qc = useQueryClient();
  // The refetch carries this tab's comment receipts (api/http.ts), so the
  // list it brings back includes the write whichever hub process answers.
  const refetch = (path?: string) => {
    if (path) {
      void qc.invalidateQueries({ queryKey: commentFileKey(apiBase, path) });
      void qc.invalidateQueries({ queryKey: commentOpenKey(apiBase) });
      return;
    }
    void qc.invalidateQueries({ queryKey: ["comments", apiBase] });
  };
  /* The hub answers a write with the thread as it now stands, so the cached
     list takes that answer at once and the refetch only confirms it in the
     background: whoever just posted sees it without a second round trip.

     A list read already in flight was asked before the write and would land
     after it, putting the old list back over the answer — so it is cancelled
     first, and the refetch that follows asks again. */
  const place = async (t: CommentThread | null, drop?: string): Promise<string | undefined> => {
    await qc.cancelQueries({ queryKey: ["comments", apiBase] });
    let affectedPath = t?.path;
    for (const [key, data] of qc.getQueriesData<{ comments: CommentThread[] }>({ queryKey: ["comments", apiBase] })) {
      if (!data) continue;
      let list = (data.comments || []).filter((c) => {
        if (c.id === drop) {
          affectedPath ??= c.path;
          return false;
        }
        return true;
      });
      if (key.length === 4 && key[2] === "file") {
        const path = key[3] as string;
        if (t) {
          const at = list.findIndex((c) => c.id === t.id);
          if (at >= 0) list = list.map((c, i) => (i === at ? t : c));
          else if (t.path === path) list = [...list, t];
        }
        qc.setQueryData(key, { ...data, comments: list });
      } else if (key.length === 3 && key[2] === "open") {
        if (t) {
          if (t.resolved) {
            list = list.filter((c) => c.id !== t.id);
          } else {
            const at = list.findIndex((c) => c.id === t.id);
            list = at >= 0 ? list.map((c, i) => (i === at ? t : c)) : [...list, t];
          }
        }
        qc.setQueryData(key, { ...data, comments: list });
      }
    }
    return affectedPath;
  };
  return {
    create: async (path: string, body: string, anchor?: CommentAnchor, sha?: string) => {
      const r = await postJSON<{ comment: CommentThread }>(apiBase + "comments", { path, body, anchor, sha });
      await place(r.comment);
      refetch(r.comment?.path ?? path);
      return r.comment;
    },
    act: async (id: string, action: "reply" | "resolve" | "reopen", body = "") => {
      const r = await postJSON<{ comment?: CommentThread }>(apiBase + "comments/" + id, { action, body });
      const affected = r?.comment ? await place(r.comment) : undefined;
      refetch(affected);
    },
    // Gone from the list before the hub answers; a refusal is put back by the
    // refetch, which runs either way.
    remove: async (id: string) => {
      const affected = await place(null, id);
      try {
        await api("DELETE", apiBase + "comments/" + id);
      } finally {
        refetch(affected);
      }
    },
  };
}
