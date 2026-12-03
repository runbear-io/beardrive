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
// superseded it before applying to the editor or cache.
export async function reconcileRestoreHead(
  out: { folded?: boolean; blob?: string; head_blob?: string; text?: string } | undefined,
  deps: RestoreReconcileDeps,
): Promise<void> {
  const folded = !!out?.folded;
  let inline =
    folded && typeof out?.text === "string" && !!out?.blob && out?.head_blob === out.blob
      ? { sha: out.blob, text: out.text }
      : undefined;
  for (let guard = 0; guard < 4; guard++) {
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
    return;
  }
  await deps.cancelQueries();
  const fresh = await deps.fetchHead(undefined);
  const held = folded && !!out?.blob && fresh.kind === "text" && fresh.sha === out.blob;
  deps.applyHead(fresh, held);
}
