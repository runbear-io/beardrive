import { useSyncExternalStore } from "react";

// The sidebar's search field and the filtered tree are rendered by different
// owners (the project nav vs. the browser's tree slot), so the query and the
// highlighted hit live here, in the same in-repo-emitter spirit as search.ts.
// The tree registers how many rows it shows and how to open one; the field
// drives selection and activation from the keyboard.

interface State {
  query: string;
  sel: number;
}

let state: State = { query: "", sel: 0 };
let count = 0;
let activate: ((i: number) => void) | null = null;
let ready = false;
let pendingEnter = false;
const listeners = new Set<() => void>();

function set(next: State) {
  state = next;
  for (const l of listeners) l();
}

export function useSidebarSearch(): State {
  return useSyncExternalStore(
    (l) => {
      listeners.add(l);
      return () => listeners.delete(l);
    },
    () => state,
  );
}

export function setFilterQuery(query: string) {
  pendingEnter = false;
  if (query !== state.query) set({ query, sel: 0 });
}

export function clearFilter() {
  setFilterQuery("");
}

// `n` counts every selectable row, the "More results" footer included.
export function registerFilterResults(n: number, fn: ((i: number) => void) | null, isReady = true) {
  count = n;
  activate = fn;
  ready = isReady;
  if (isReady && n > 0 && state.sel >= n) {
    const clamped = Math.max(0, n - 1);
    if (clamped !== state.sel) set({ ...state, sel: clamped });
  }
  if (isReady && pendingEnter && fn) {
    pendingEnter = false;
    fn(Math.min(state.sel, Math.max(0, n - 1)));
  }
}

export function resetFilterResults() {
  count = 0;
  activate = null;
  ready = false;
  pendingEnter = false;
}

export function moveFilterSel(delta: number) {
  pendingEnter = false;
  if (count <= 0) return;
  set({ ...state, sel: (state.sel + delta + count) % count });
}

export function setFilterSel(i: number) {
  pendingEnter = false;
  if (count <= 0) return;
  const clamped = Math.max(0, Math.min(i, count - 1));
  if (clamped !== state.sel) set({ ...state, sel: clamped });
}

export function activateFilterSel() {
  if (!ready || !activate) {
    pendingEnter = true;
    return;
  }
  pendingEnter = false;
  activate(state.sel);
}
