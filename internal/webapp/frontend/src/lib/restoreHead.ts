import type { BlobText } from "./sniff";

export interface QuerySnapshot {
  updatedAt: number;
  sha?: string;
  fetching?: boolean;
}

export interface RestoreReconcileDeps {
  cancelQueries: () => Promise<void>;
  querySnapshot: () => QuerySnapshot;
  fetchHead: (inline?: { sha: string; text: string }) => Promise<BlobText>;
  applyHead: (head: BlobText, held: boolean) => void;
}

// Revalidates any inline restore payload against the current head after
// cancelling in-flight text queries and checks that no newer read or fetch
// superseded it before applying. Returns false if contention persists across
// all attempts so the caller hands off to the pending-restore recovery path.
export async function reconcileRestoreHead(
  out: { folded?: boolean; blob?: string; head_blob?: string; text?: string } | undefined,
  deps: RestoreReconcileDeps,
): Promise<boolean> {
  const folded = !!out?.folded;
  let inline =
    folded && typeof out?.text === "string" && !!out?.blob && out?.head_blob === out.blob
      ? { sha: out.blob, text: out.text }
      : undefined;
  for (let guard = 0; guard < 5; guard++) {
    await deps.cancelQueries();
    const before = deps.querySnapshot();
    const head = await deps.fetchHead(inline);
    const after = deps.querySnapshot();
    const superseded =
      after.updatedAt > before.updatedAt ||
      (after.sha !== undefined && after.sha !== before.sha) ||
      !!after.fetching;
    if (superseded) {
      // A newer read or concurrent fetch observed the head move while ours was
      // in flight; discard inline and re-read the live head after cancelling.
      inline = undefined;
      continue;
    }
    const held = folded && !!out?.blob && head.kind === "text" && head.sha === out.blob;
    deps.applyHead(head, held);
    return true;
  }
  return false;
}

// Checks against the live snapshot's Lamport-winning blob rather than chronological
// history[0]: skewed clocks can leave a non-winning edit first in history order.
export function isCurrentFileVersion(version: string, currentBlob?: string | null): boolean {
  return !!version && typeof currentBlob === "string" && currentBlob !== "" && currentBlob === version;
}
