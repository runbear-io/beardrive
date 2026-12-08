import type { SearchResult } from "../api/types";
import type { Range } from "./fuzzy";

export interface PaletteHitItem {
  icon: string;
  label: string;
  hint?: string;
  kind: "file" | "folder" | "project" | "page" | "action";
  group?: string;
  run: () => void;
}

export interface PaletteHit<T extends PaletteHitItem = PaletteHitItem> {
  key: string;
  item: T;
  score: number;
  ranges: readonly Range[];
  typo?: boolean;
}

export const PALETTE_LIMIT = 40;
export const PALETTE_TYPO_LIMIT = 15;

export function mergePaletteHits<T extends PaletteHitItem>(
  localHits: readonly { index: number; score: number; ranges: readonly Range[] }[],
  items: readonly T[],
  remote: SearchResult | undefined,
  onOpenPath?: (path: string) => void,
): PaletteHit<T>[] {
  const clean: PaletteHit<T>[] = [];
  const typos: PaletteHit<T>[] = [];

  for (const h of localHits) {
    clean.push({
      key: "local:" + h.index,
      item: items[h.index],
      score: Number.isFinite(h.score) ? h.score : 1e12,
      ranges: h.ranges,
    });
  }

  if (onOpenPath && remote) {
    for (const d of remote.dirs) {
      const hit: PaletteHit<T> = {
        key: "dir:" + d.path,
        item: { icon: "folder", label: d.path, kind: "folder", run: () => onOpenPath(d.path) } as T,
        score: Number.isFinite(d.score) ? d.score : 1e12,
        ranges: d.ranges,
        typo: d.typo,
      };
      if (d.typo) typos.push(hit);
      else clean.push(hit);
    }
    for (const f of remote.files) {
      const hit: PaletteHit<T> = {
        key: "file:" + f.path,
        item: {
          icon: f.link ? "link" : "doc",
          label: f.path,
          kind: "file",
          run: () => onOpenPath(f.path),
        } as T,
        score: Number.isFinite(f.score) ? f.score : 1e12,
        ranges: f.ranges,
        typo: f.typo,
      };
      if (f.typo) typos.push(hit);
      else clean.push(hit);
    }
  }

  const byScore = (a: PaletteHit<T>, b: PaletteHit<T>) =>
    b.score - a.score || a.item.label.length - b.item.label.length;
  clean.sort(byScore);
  typos.sort(byScore);
  return [...clean.slice(0, PALETTE_LIMIT), ...typos.slice(0, PALETTE_TYPO_LIMIT)].slice(0, PALETTE_LIMIT);
}
