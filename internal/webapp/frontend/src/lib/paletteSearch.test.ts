import { test } from "node:test";
import assert from "node:assert/strict";
import { mergePaletteHits, PALETTE_TYPO_LIMIT } from "./paletteSearch.ts";

test("mergePaletteHits keeps clean hits above separated typo bucket capped at 15 (INV-24)", () => {
  const remote = {
    query: "guide",
    dir_count: 1,
    file_count: 25,
    dirs: [{ name: "typo-dir", path: "typo-dir", score: 999, ranges: [[0, 4]] as const, typo: true }],
    files: [
      { name: "clean.md", path: "docs/clean.md", score: 10, ranges: [[5, 10]] as const, typo: false },
      ...Array.from({ length: 20 }, (_, i) => ({
        name: `typo-${i}.md`,
        path: `typo-${i}.md`,
        score: 500 + i,
        ranges: [[0, 4]] as const,
        typo: true,
      })),
    ],
  };

  const merged = mergePaletteHits([], [], remote, () => {});
  assert.equal(merged[0].item.label, "docs/clean.md");
  assert.equal(merged[0].typo, false);
  const typoCount = merged.filter((h) => h.typo).length;
  assert.equal(typoCount, PALETTE_TYPO_LIMIT);
});
