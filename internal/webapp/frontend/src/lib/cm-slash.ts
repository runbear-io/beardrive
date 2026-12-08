import {
  autocompletion,
  startCompletion,
  type Completion,
  type CompletionContext,
  type CompletionResult,
} from "@codemirror/autocomplete";
import type { EditorView } from "@codemirror/view";
import { StateEffect, StateField, type Extension } from "@codemirror/state";

/* The editor's `/` menu and the two pickers it opens.

   `/` at the start of a line (or after a list marker) offers the meeting
   commands; `@` completes a person; `[[` completes a file from the project
   tree. All three are CodeMirror completions, so the insertions are ordinary
   local edits and reach the shared document like typing does. */

export interface SlashFileCandidate {
  path: string;
  ranges?: readonly (readonly [number, number])[];
}

export type SlashOptions = {
  // Display names to offer after `@`: the note's section headings and the
  // people in the room.
  people: () => string[];
  // Project file hits, for `[[` (with optional server search match ranges).
  files: (query: string, signal?: AbortSignal) => Promise<SlashFileCandidate[]>;
  me: string;
  // The previous meeting note's open `- [ ]` lines, or null when there is
  // no previous note. Absent outside meeting notes.
  carryOver?: () => Promise<{ from: string; items: string[] } | null>;
  onNotice?: (msg: string) => void;
};

const handle = (name: string) => name.trim().split(/\s+/)[0];

function insert(view: EditorView, from: number, to: number, text: string, cursor = text.length) {
  view.dispatch({
    changes: { from, to, insert: text },
    selection: { anchor: from + cursor },
    userEvent: "input.complete",
  });
}

let nextCarryId = 0;
export const setCarryAnchor = StateEffect.define<{ id: number; pos: number | null }>();
export const carryAnchorField = StateField.define<ReadonlyMap<number, number>>({
  create: () => new Map(),
  update(value, tr) {
    let next: Map<number, number> | null = null;
    if (tr.docChanged && value.size > 0) {
      next = new Map();
      for (const [id, pos] of value) next.set(id, tr.changes.mapPos(pos));
    }
    for (const e of tr.effects) {
      if (e.is(setCarryAnchor)) {
        if (!next) next = new Map(value);
        if (e.value.pos === null) next.delete(e.value.id);
        else next.set(e.value.id, e.value.pos);
      }
    }
    return next ?? value;
  },
});

export function toCompletionMatchPairs(
  label: string,
  path: string,
  ranges?: readonly (readonly [number, number])[],
): number[] {
  if (!ranges?.length) return [];
  const cut = path.lastIndexOf("/") + 1;
  const pairs: number[] = [];
  for (const [start, end] of ranges) {
    const a = Math.max(0, start - cut);
    const b = Math.min(label.length, end - cut);
    if (b > a) pairs.push(a, b);
  }
  return pairs;
}

const WIKI_DEBOUNCE_MS = 120;

export function slashMenu(o: SlashOptions): Extension {
  const commands = (ctx: CompletionContext): CompletionResult | null => {
    const m = ctx.matchBefore(/(?:^|\s)\/\w*$/);
    if (!m) return null;
    const line = ctx.state.doc.lineAt(ctx.pos);
    const before = ctx.state.sliceDoc(line.from, m.from + (m.text.startsWith("/") ? 0 : 1));
    if (!/^\s*(?:[-*+]\s+(?:\[[ xX]\]\s+)?)?$/.test(before)) return null;
    const from = m.from + (m.text.startsWith("/") ? 0 : 1);
    const listed = /[-*+]\s+$/.test(before);
    const tasked = /\]\s+$/.test(before);
    const opts: Completion[] = [
      {
        label: "/action",
        displayLabel: "Action item",
        detail: "- [ ] with an owner",
        section: "Meeting",
        apply: (view, _c, f, t) => {
          const lead = tasked ? "" : listed ? "[ ] " : "- [ ] ";
          const owner = ` @${handle(o.me)}`;
          insert(view, f, t, lead + owner, lead.length);
        },
      },
      {
        label: "/mention",
        displayLabel: "Mention someone",
        detail: "@name",
        section: "Meeting",
        apply: (view, _c, f, t) => {
          insert(view, f, t, "@");
          startCompletion(view);
        },
      },
      {
        label: "/link",
        displayLabel: "Link a file",
        detail: "[[ file from this project",
        section: "Meeting",
        apply: (view, _c, f, t) => {
          insert(view, f, t, "[[]]", 2);
          startCompletion(view);
        },
      },
    ];
    if (o.carryOver) {
      const carry = o.carryOver;
      opts.push({
        label: "/carry",
        displayLabel: "Carry over from last meeting",
        detail: "open - [ ] items",
        section: "Meeting",
        apply: (view, _c, f, t) => {
          const reqId = ++nextCarryId;
          view.dispatch({
            changes: { from: f, to: t, insert: "" },
            selection: { anchor: f },
            effects: setCarryAnchor.of({ id: reqId, pos: f }),
            userEvent: "input.complete",
          });
          void carry().then((r) => {
            const anchor = view.state.field(carryAnchorField, false)?.get(reqId);
            view.dispatch({ effects: setCarryAnchor.of({ id: reqId, pos: null }) });
            if (!r) return o.onNotice?.("No earlier meeting note in this folder.");
            if (!r.items.length) return o.onNotice?.(`No open items in ${r.from.split("/").pop()}.`);
            const rawAt = anchor ?? view.state.selection.main.head;
            const at = Math.max(0, Math.min(rawAt, view.state.doc.length));
            const ln = view.state.doc.lineAt(at);
            // Replace an empty bullet the menu was opened on; otherwise insert
            // the list on its own lines.
            const blank = /^\s*(?:[-*+]\s*(?:\[[ xX]\]\s*)?)?$/.test(ln.text);
            const text = r.items.join("\n");
            if (blank) insert(view, ln.from, ln.to, text);
            else insert(view, at, at, "\n" + text);
          });
        },
      });
    }
    return { from, options: opts, filter: true };
  };

  const mentions = (ctx: CompletionContext): CompletionResult | null => {
    const m = ctx.matchBefore(/(?:^|[\s(])@[\w.-]*$/);
    if (!m) return null;
    const from = m.from + m.text.indexOf("@");
    const names = [...new Set(o.people().map(handle).filter(Boolean))];
    return {
      from,
      options: names.map((n) => ({ label: "@" + n, type: "variable", apply: "@" + n + " " })),
    };
  };

  const matchMap = new WeakMap<Completion, number[]>();
  let activeController: AbortController | null = null;

  const files = async (ctx: CompletionContext): Promise<CompletionResult | null> => {
    const m = ctx.matchBefore(/\[\[[^\]\n]*$/);
    if (!m) return null;
    const query = m.text.slice(2);
    const after = ctx.state.sliceDoc(ctx.pos, ctx.pos + 2);

    activeController?.abort();
    const ctrl = new AbortController();
    activeController = ctrl;
    ctx.addEventListener("abort", () => ctrl.abort(), { onDocChange: true });

    if (query.trim()) {
      await new Promise<void>((resolve) => {
        const timer = setTimeout(() => resolve(), WIKI_DEBOUNCE_MS);
        ctrl.signal.addEventListener(
          "abort",
          () => {
            clearTimeout(timer);
            resolve();
          },
          { once: true },
        );
      });
      if (ctrl.signal.aborted || ctx.aborted) return null;
    }

    const candidates = await o.files(query, ctrl.signal);
    if (ctrl.signal.aborted || ctx.aborted) return null;

    const options: Completion[] = candidates.map((c) => {
      const name = (c.path.split("/").pop() ?? c.path).replace(/\.md$/i, "");
      const comp: Completion = {
        label: name,
        detail: c.path.includes("/") ? c.path.slice(0, c.path.lastIndexOf("/")) : "",
        apply: (view: EditorView, _c: Completion, f: number, t: number) =>
          insert(view, f, t + (after === "]]" ? 2 : 0), name + "]]"),
      };
      const pairs = toCompletionMatchPairs(name, c.path, c.ranges);
      if (pairs.length) matchMap.set(comp, pairs);
      return comp;
    });

    return {
      from: m.from + 2,
      filter: false,
      getMatch: (completion) => matchMap.get(completion) ?? [],
      options,
    };
  };

  return [
    carryAnchorField,
    autocompletion({
      override: [commands, mentions, files],
      activateOnTyping: true,
      icons: false,
    }),
  ];
}
