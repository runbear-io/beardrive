import { test } from "node:test";
import assert from "node:assert/strict";
import {
  activateFilterSel,
  moveFilterSel,
  registerFilterResults,
  resetFilterResults,
  setFilterQuery,
  useSidebarSearch,
} from "./sidebarSearch.ts";

void useSidebarSearch;

test("sidebarSearch does not deadlock keyboard nav or Enter when error fallback registers 1 actionable row (INV-16)", () => {
  resetFilterResults();
  setFilterQuery("docs");
  let opened = "";
  // Simulate TreeFilter error registration (count=1, ready=true -> requestSearch).
  registerFilterResults(1, () => {
    opened = "palette:docs";
  }, true);
  moveFilterSel(1);
  activateFilterSel();
  assert.equal(opened, "palette:docs");
});

test("sidebarSearch flushes pendingEnter once async ready settles (INV-16)", () => {
  resetFilterResults();
  setFilterQuery("guide");
  let picked = -1;
  registerFilterResults(1, null, false);
  activateFilterSel();
  assert.equal(picked, -1);
  registerFilterResults(2, (i) => {
    picked = i;
  }, true);
  assert.equal(picked, 0);
});
