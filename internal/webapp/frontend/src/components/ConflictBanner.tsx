import { useEffect, useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { getJSON, postJSON, putText } from "../api/http";
import type { HistoryEntry } from "../api/types";
import { displayName } from "../util";
import type { Conflict } from "../lib/conflict";
import { revalidateBrowsePaths } from "../hooks/useBrowse";
import { localWrites } from "../lib/collabroute";
import type { QueryClient } from "@tanstack/react-query";
import { fetchBlobText, fetchFileHeadSha, fileURLFor, textQueryOptions } from "../hooks/useBlob";
import { toast } from "../toast";
import { DiffView } from "./DiffView";
import { Icon } from "./shell";

/* A conflict copy is an ordinary file with an alarming name, and the README
   is the only place that ever explained it. This banner is what makes the
   guarantee visible where a user actually meets the file: two devices edited
   at once, nothing was dropped, and the other version is one click away.

   The name carries everything (see lib/conflict.ts), so the explanation needs
   no request. Comparing and resolving do, and only on demand: a diff of the
   two versions, keeping this one (written over the original, then the copy
   removed), or removing the copy. Reuses VersionBanner's .vbanner styles:
   same shape, same job. */
export function ConflictBanner(props: {
  conflict: Conflict;
  apiBase?: string;
  // The path of this conflict copy — what Remove deletes and Keep reads.
  conflictPath?: string;
  canEdit?: boolean;
  /* Where this account can only read (a folder prefix, or "this project"):
     Keep and Remove are hidden there, and without a reason the banner read
     as a resolve page with nothing to resolve (UX round 6). */
  readOnlyIn?: string;
  /* The recovered original only when the project actually holds it:
     conflictName truncates a long base name before appending the suffix, so
     the name we recover can be one that never existed. The explanation is
     the point; the link is the bonus. */
  originalHref?: () => void;
  originalExists?: boolean;
  onResolved?: (targetPath: string) => void;
}) {
  const { conflict, apiBase, conflictPath, canEdit, readOnlyIn, originalHref, originalExists, onResolved } = props;
  const qc = useQueryClient();
  const [showDiff, setShowDiff] = useState(false);
  const [busy, setBusy] = useState(false);
  const [confirmRemove, setConfirmRemove] = useState(false);
  const [viewedCopy, setViewedCopy] = useState<{ url: string; sha: string }>();
  const copyURL = apiBase && conflictPath ? fileURLFor(apiBase, conflictPath) : "";
  const viewedCopySha = viewedCopy?.url === copyURL ? viewedCopy.sha : undefined;
  useEffect(() => {
    setViewedCopy(undefined);
    setConfirmRemove(false);
    if (!copyURL) return;
    let active = true;
    void fetchFileHeadSha(copyURL).then((head) => {
      if (active && head.exists) {
        setViewedCopy((current) => current?.url === copyURL ? current : { url: copyURL, sha: head.sha });
      }
    }).catch(() => {
      // Opening Remove retries verification; confirmation never deletes blindly.
    });
    return () => { active = false; };
  }, [copyURL]);
  const who = conflict.device || "another device";
  /* Whose version this copy holds. The name carries only a device slug — the
     same for every account on a shared Mac, "webhost" for the hub's own door —
     and the copy's own history names whoever wrote the COPY, not its text.
     The sync engine journals the losing op on the original path too, so the
     original's history entry with this copy's exact bytes is its author. */
  const origHistory = useQuery({
    queryKey: ["history", apiBase, "conflict-author", conflict.original],
    queryFn: () =>
      getJSON<{ entries: HistoryEntry[] }>(
        (apiBase || "") + "history?path=" + encodeURIComponent(conflict.original) + "&n=200",
      ),
    enabled: !!apiBase && !!viewedCopySha,
    staleTime: 60_000,
  });
  const author = viewedCopySha
    ? // History is newest first: the OLDEST entry with these bytes wrote them;
      // a later write of the same bytes (a Keep, a revert) only repeated them.
      origHistory.data?.entries?.filter((e) => e.blob === viewedCopySha).at(-1)
    : undefined;
  /* The hub's own door (browser and MCP writes) journals under the hub's
     device; its name ("webhost") told the reader nothing about whose version
     this is, and the person's name already answers that. */
  const authorDevice = author?.device?.hub ? undefined : author?.device?.name;
  const actionable = !!(apiBase && conflictPath);
  const compare = actionable && !!originalHref && showDiff;
  const orig = useQuery({ ...textQueryOptions(fileURLFor(apiBase || "", conflict.original)), enabled: compare });
  const copy = useQuery({ ...textQueryOptions(fileURLFor(apiBase || "", conflictPath || "")), enabled: compare });

  const invalidateChanges = async () => {
    const affected = [conflict.original];
    if (conflictPath) affected.push(conflictPath);
    if (apiBase) await revalidateBrowsePaths(qc, apiBase, affected);
    qc.invalidateQueries({ queryKey: ["history", apiBase] });
    qc.invalidateQueries({ queryKey: ["history-summary", apiBase] });
  };

  const removeCopy = async (sha: string) => {
    if (!apiBase || !conflictPath) throw new Error("No conflict copy selected.");
    await postJSON(apiBase + "remove", { path: conflictPath, if_match: sha });
    await invalidateChanges();
  };

  const beginRemove = async () => {
    setBusy(true);
    try {
      if (!viewedCopySha) {
        const head = await fetchFileHeadSha(copyURL);
        if (!head.exists) throw new Error("The conflict copy no longer exists.");
        setViewedCopy({ url: copyURL, sha: head.sha });
      }
      setConfirmRemove(true);
    } catch (e) {
      toast("Could not verify the conflict copy: " + (e as Error).message, true);
    } finally {
      setBusy(false);
    }
  };

  const keep = async () => {
    if (!apiBase || !conflictPath) return;
    setBusy(true);
    try {
      const mine = await fetchBlobText(fileURLFor(apiBase, conflictPath));
      if (mine.kind !== "text") throw new Error("Only a text file can be kept from the browser — download it instead.");
      if (!mine.sha) throw new Error("Could not verify this conflict copy's version.");
      if (viewedCopySha && mine.sha !== viewedCopySha) {
        setViewedCopy({ url: copyURL, sha: mine.sha });
        qc.invalidateQueries({ queryKey: ["text", copyURL] });
        await invalidateChanges();
        toast("The conflict copy changed since you opened it — review the updated version before keeping it", true);
        return;
      }
      // HEAD verifies every original, including binary and oversized files.
      const origHead = await fetchFileHeadSha(fileURLFor(apiBase, conflict.original));
      const res = await putText(
        apiBase + "upload/content?path=" + encodeURIComponent(conflict.original),
        mine.text,
        origHead.exists ? origHead.sha : undefined,
        true, // the user knowingly picked this version, even if it is shorter
        false,
        false,
        !origHead.exists,
      );
      qc.invalidateQueries({ queryKey: ["text", fileURLFor(apiBase, conflict.original)] });
      qc.invalidateQueries({ queryKey: ["text", copyURL] });
      qc.invalidateQueries({ queryKey: ["render", apiBase, conflict.original] });
      if (res.merged || res.parked || (res.path && res.path !== conflict.original)) {
        await invalidateChanges();
        toast(
          res.parked
            ? `The original changed meanwhile — saved as ${res.parked} and kept this copy`
            : "The original changed meanwhile — merged this version in and kept the copy",
          true,
        );
        return;
      }
      try {
        await removeCopy(mine.sha);
      } catch {
        await invalidateChanges();
        toast("Updated the original, but kept the conflict copy because it changed meanwhile", true);
        return;
      }
      toast("Kept this version and removed conflict copy");
      if (localWrites) void refreshWhenLocalCatchesUp(qc, apiBase, conflict.original, conflictPath);
      onResolved?.(conflict.original);
    } catch (e) {
      toast("Could not keep this version: " + (e as Error).message, true);
    } finally {
      setBusy(false);
    }
  };

  const remove = async () => {
    if (!conflictPath) return;
    setBusy(true);
    try {
      if (!viewedCopySha) throw new Error("Could not verify this conflict copy's version.");
      await removeCopy(viewedCopySha);
      toast("Removed conflict copy");
      if (localWrites && apiBase) void refreshWhenLocalCatchesUp(qc, apiBase, conflict.original, conflictPath);
      onResolved?.(originalHref ? conflict.original : conflictPath.split("/").slice(0, -1).join("/"));
    } catch (e) {
      toast("Could not remove the conflict copy: " + (e as Error).message, true);
    } finally {
      setBusy(false);
      setConfirmRemove(false);
    }
  };

  const o = orig.data;
  const c = copy.data;
  return (
    <>
      <div className="vbanner" role="status">
        <span className="vb-icon">
          <Icon name="alert" />
        </span>
        <div className="vb-text">
          <b>Conflict copy — a concurrent edit, preserved</b>
          <span>
            {author ? (
              <>
                This copy holds <b>{displayName(author)}</b>&rsquo;s version
                {authorDevice ? <> from {authorDevice}</> : null}, saved{" "}
                {new Date(author.time).toLocaleString()}. The file changed somewhere else at the
                same time, so BearDrive kept both.{" "}
              </>
            ) : (
              <>
                {who} edited this file at the same time as someone else on{" "}
                {conflict.when.toLocaleString()}. Rather than drop either version,
                BearDrive kept that one here.{" "}
              </>
            )}
            {actionable && !canEdit && readOnlyIn && (
              <>
                You can only read {readOnlyIn === "this project" ? readOnlyIn : <code>{readOnlyIn}</code>}, so you
                can&rsquo;t resolve this conflict here. Ask someone who can edit it.{" "}
              </>
            )}
            {originalHref ? (
              <>The other version lives at <code>{conflict.original}</code></>
            ) : originalExists === false ? (
              <>The original file is no longer at its former path.</>
            ) : null}
          </span>
        </div>
        {(originalHref || (actionable && canEdit)) && (
          <div className="vb-actions">
            {originalHref && (
              <button className="ai-btn" onClick={originalHref}>
                Open the other version
              </button>
            )}
            {actionable && originalHref && (
              <button className="ai-btn" aria-expanded={showDiff} onClick={() => setShowDiff((v) => !v)}>
                {showDiff ? "Hide diff" : "Compare"}
              </button>
            )}
            {actionable && canEdit && (
              <>
                <button className="ai-btn" disabled={busy} onClick={keep}>
                  Keep this version
                </button>
                {confirmRemove && viewedCopySha ? (
                  <>
                    <button className="ai-btn" disabled={busy} onClick={remove}>
                      Confirm remove
                    </button>
                    <button className="ai-btn" disabled={busy} onClick={() => setConfirmRemove(false)}>
                      Cancel
                    </button>
                  </>
                ) : (
                  <button className="ai-btn" disabled={busy} onClick={beginRemove}>
                    Remove copy
                  </button>
                )}
              </>
            )}
          </div>
        )}
      </div>
      {compare &&
        apiBase &&
        conflictPath &&
        (orig.isError || copy.isError ? (
          <div className="dv dv-msg">Could not load one of the versions.</div>
        ) : !o || !c ? (
          <div className="dv dv-msg">Loading changes…</div>
        ) : o.kind === "text" && c.kind === "text" && o.sha && c.sha ? (
          <>
            {/* Unlabeled, a reader could not tell which side was which. */}
            <div className="dv dv-msg dv-legend">
              <span className="dv-del">− {conflict.original} (current file)</span>
              <span className="dv-add">+ this conflict copy</span>
            </div>
            <DiffView apiBase={apiBase} path={conflictPath} prev={o.sha} cur={c.sha} />
          </>
        ) : (
          <div className="dv dv-msg">These versions cannot be compared here — open each to see them.</div>
        ))}
    </>
  );
}

/* Mac app: Keep and Remove are hub writes, but this window reads the LOCAL
   volume, which catches up when the sync engine pulls — the sidecar wakes it
   right after the write (wakeAfterWrite). The refetch the resolve itself
   triggered can still see the copy, and nothing looked again, so the banner
   and "· 1 conflict" stayed until a reload. Watch the original's local stat
   until the copy is gone, then refresh the browse queries once. Bounded: a
   pull that never lands gives up after a minute. */
async function refreshWhenLocalCatchesUp(qc: QueryClient, apiBase: string, original: string, copy: string) {
  const url = apiBase + "resolve?stat=1&path=" + encodeURIComponent(original);
  for (const deadline = Date.now() + 60_000; Date.now() < deadline; ) {
    await new Promise((r) => setTimeout(r, 1_000));
    try {
      const st = await getJSON<{ conflict_copies?: string[] }>(url);
      if (st.conflict_copies?.includes(copy)) continue;
    } catch {
      /* the original is gone too: the refresh below still clears the copy */
    }
    await revalidateBrowsePaths(qc, apiBase, [original, copy]);
    return;
  }
}
