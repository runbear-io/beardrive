import type { BlobText } from "./sniff";

export interface RestoreReconcileDeps {
  cancelQueries: () => Promise<void>;
  fetchHead: (inline?: { sha: string; text: string }) => Promise<BlobText>;
  applyHead: (head: BlobText, held: boolean) => void;
}

// Revalidates any inline restore payload against the current head after
// cancelling in-flight text queries so a delayed fetch or concurrent server
// write cannot leave a stale restored version marked as held.
export async function reconcileRestoreHead(
  out: { folded?: boolean; blob?: string; head_blob?: string; text?: string } | undefined,
  deps: RestoreReconcileDeps,
): Promise<void> {
  const folded = !!out?.folded;
  const inline =
    folded && typeof out?.text === "string" && !!out?.blob && out?.head_blob === out.blob
      ? { sha: out.blob, text: out.text }
      : undefined;
  await deps.cancelQueries();
  const head = await deps.fetchHead(inline);
  const held = folded && !!out?.blob && head.kind === "text" && head.sha === out.blob;
  deps.applyHead(head, held);
}
