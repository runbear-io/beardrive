import { useEffect, useMemo, useRef, useState } from "react";
import { Icon } from "./shell";
import { Marked } from "./Marked";
import { Command, CommandGroup, CommandInput, CommandItem, CommandList } from "@/components/ui/command";
import { Dialog, DialogContent, DialogTitle } from "@/components/ui/dialog";
import { prepare, search, type Prepared, type Range } from "@/lib/fuzzy";
import { PALETTE_LIMIT, mergePaletteHits, type PaletteHitItem } from "../lib/paletteSearch";
import { useSearch } from "../hooks/useSearch";

/* ---- command palette (⌘K / Ctrl+K) ----
   One box for everything: jump to any file or folder, go to the project's
   pages, switch projects, and run actions on the open file. Empty, it lists
   the files you opened last and what you can do, in sections. Typing ranks
   everything in one list, best match first. */

export type PaletteItem = PaletteHitItem;

const LIMIT = PALETTE_LIMIT;
const RECENT = 5;

const NAV_KEYS = new Set(["ArrowDown", "ArrowUp", "Home", "End", "PageDown", "PageUp"]);

function Row({ item, ranges, hint }: { item: PaletteItem; ranges: readonly Range[]; hint?: string }) {
  const path = item.kind === "file" || item.kind === "folder";
  const cut = path ? item.label.lastIndexOf("/") + 1 : 0;
  return (
    <>
      <span className="picon">
        <Icon name={item.icon} />
      </span>
      <span className="ptext">
        <Marked className="plabel" text={item.label.slice(cut)} ranges={ranges} offset={cut} />
        {path && cut > 0 && <Marked className="ploc" text={item.label.slice(0, cut - 1)} ranges={ranges} />}
        {!path && hint && <span className="ploc">{hint}</span>}
      </span>
      {!path && <span className="pkind">{item.kind}</span>}
    </>
  );
}

export function Palette({
  open,
  onClose,
  candidates,
  apiBase = "",
  onOpenPath,
  recent = [],
  initialQuery = "",
}: {
  open: boolean;
  onClose: () => void;
  candidates: () => PaletteItem[];
  apiBase?: string;
  onOpenPath?: (path: string) => void;
  recent?: string[]; // file paths, newest first
  initialQuery?: string; // what the sidebar's filter already had typed
}) {
  const [query, setQuery] = useState("");
  const [selectedValue, setSelectedValue] = useState("");
  // Track explicit user navigation (arrows / real pointer movement) so async
  // search results preserve the user's choice instead of overriding it.
  const userNavigatedRef = useRef(false);
  const autoRunOnSettleRef = useRef<string | null>(null);
  const pointerPosRef = useRef<{ x: number; y: number } | null>(null);

  useEffect(() => {
    if (open) {
      setQuery(initialQuery);
      userNavigatedRef.current = false;
      autoRunOnSettleRef.current = null;
      setSelectedValue("");
      pointerPosRef.current = null;
    } else {
      autoRunOnSettleRef.current = null;
    }
  }, [open, initialQuery]);

  // Static items (pages, projects, actions); files and folders come from /search.
  const items = useMemo(() => (open ? candidates() : []), [open, candidates]);
  const q = query.trim();
  const typing = q !== "";

  const prepared: Prepared[] = useMemo(() => (typing ? items.map((i) => prepare(i.label)) : []), [items, typing]);
  const localHits = useMemo(() => search(query, prepared, { limit: LIMIT }).hits, [query, prepared]);

  const remoteQ = useSearch({
    scope: "palette",
    apiBase,
    query: q,
    buildUrl: (dq) =>
      apiBase +
      "search?q=" +
      encodeURIComponent(dq) +
      "&kind=all&limit_dirs=40&limit_files=40&exclude_conflicts=1&pool=unified",
    enabled: open && !!apiBase && typing,
  });

  const remoteData = remoteQ.isExactMatch ? remoteQ.data : undefined;
  const mergedHits = useMemo(
    () => (typing ? mergePaletteHits(localHits, items, remoteData, onOpenPath) : []),
    [typing, localHits, items, remoteData, onOpenPath],
  );

  const sections = useMemo(() => {
    const out = new Map<string, PaletteItem[]>();
    if (onOpenPath && recent.length) {
      out.set(
        "Recent",
        recent.slice(0, RECENT).map((p) => ({
          icon: "doc",
          label: p,
          kind: "file" as const,
          run: () => onOpenPath(p),
        })),
      );
    }
    for (const i of items) if (i.group) (out.get(i.group) ?? out.set(i.group, []).get(i.group)!).push(i);
    return [...out];
  }, [items, recent, onOpenPath]);

  useEffect(() => {
    if (!typing) return;
    if (!mergedHits.length) {
      if (selectedValue !== "") setSelectedValue("");
      return;
    }
    if (!userNavigatedRef.current || !mergedHits.some((h) => h.key === selectedValue)) {
      setSelectedValue(mergedHits[0].key);
    }
  }, [typing, mergedHits, selectedValue]);

  const run = (item: PaletteItem) => {
    userNavigatedRef.current = false;
    autoRunOnSettleRef.current = null;
    onClose();
    item.run();
  };

  useEffect(() => {
    if (!open || !typing || autoRunOnSettleRef.current !== q) return;
    if (!remoteQ.isExactMatch && remoteQ.isFetching) return;
    if (!remoteQ.isExactMatch && remoteQ.debouncedQuery !== q) return;
    autoRunOnSettleRef.current = null;
    if (mergedHits.length > 0 && !userNavigatedRef.current) {
      run(mergedHits[0].item);
    }
  });

  return (
    <Dialog open={open} onOpenChange={(o) => !o && onClose()}>
      <DialogContent id="palette" className="palette" showCloseButton={false} aria-describedby={undefined}>
        <DialogTitle className="sr-only">Search file names, projects and actions</DialogTitle>
        <Command
          shouldFilter={false}
          loop
          value={typing ? selectedValue : undefined}
          onValueChange={(v) => {
            if (typing) setSelectedValue(v);
          }}
        >
          <div id="palette-inputwrap">
            <Icon name="search" />
            <CommandInput
              placeholder="Search file names, projects, actions…"
              autoComplete="off"
              spellCheck={false}
              value={query}
              onValueChange={(v) => {
                // Typing resets keyboard navigation; never mark userNavigatedRef here.
                userNavigatedRef.current = false;
                autoRunOnSettleRef.current = null;
                setQuery(v);
              }}
              onKeyDown={(e) => {
                if (NAV_KEYS.has(e.key)) {
                  userNavigatedRef.current = true;
                  autoRunOnSettleRef.current = null;
                } else if (
                  e.key === "Enter" &&
                  typing &&
                  apiBase &&
                  !userNavigatedRef.current &&
                  !remoteQ.isExactMatch &&
                  !remoteQ.isError
                ) {
                  // Immediate Enter before the debounced /search request settles: flush debounce
                  // and run top match on settle, while preserving explicit ↓/↑ user picks.
                  e.preventDefault();
                  autoRunOnSettleRef.current = q;
                  remoteQ.flush();
                }
              }}
            />
          </div>
          <CommandList
            onPointerMove={(e) => {
              const prev = pointerPosRef.current;
              pointerPosRef.current = { x: e.clientX, y: e.clientY };
              if (prev && (prev.x !== e.clientX || prev.y !== e.clientY)) {
                userNavigatedRef.current = true;
              }
            }}
          >
            {typing ? (
              mergedHits.length === 0 ? (
                <div className="pempty">
                  {remoteQ.isFetching || (!!apiBase && !remoteQ.isExactMatch && !remoteQ.isError)
                    ? "Searching…"
                    : "No matches — search covers file names, projects, and actions"}
                </div>
              ) : (
                mergedHits.map((h) => (
                  <CommandItem key={h.key} value={h.key} data-kind={h.item.kind} onSelect={() => run(h.item)}>
                    <Row item={h.item} ranges={h.ranges} hint={h.item.hint} />
                  </CommandItem>
                ))
              )
            ) : (
              sections.map(([name, rows]) => (
                <CommandGroup key={name} heading={name}>
                  {rows.map((item) => (
                    <CommandItem
                      key={item.kind + ":" + item.label}
                      value={name + ":" + item.kind + ":" + item.label}
                      data-kind={item.kind}
                      onSelect={() => run(item)}
                    >
                      {/* A section named after the file already says what its actions act on. */}
                      <Row item={item} ranges={[]} hint={item.hint === name ? undefined : item.hint} />
                    </CommandItem>
                  ))}
                </CommandGroup>
              ))
            )}
          </CommandList>
          <footer id="palette-hint">↑↓ navigate · ↵ open · esc close</footer>
        </Command>
      </DialogContent>
    </Dialog>
  );
}
