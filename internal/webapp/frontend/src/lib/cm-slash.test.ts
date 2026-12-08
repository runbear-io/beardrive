import { test } from "node:test";
import assert from "node:assert/strict";
import { EditorState } from "@codemirror/state";
import { carryAnchorField, setCarryAnchor, toCompletionMatchPairs } from "./cm-slash.ts";

test("toCompletionMatchPairs maps full-path search ranges into basename match pairs (INV-18)", () => {
  assert.deepEqual(toCompletionMatchPairs("guide", "docs/sub/guide.md", [[0, 4], [9, 12], [13, 14]]), [
    0,
    3,
    4,
    5,
  ]);
  assert.deepEqual(toCompletionMatchPairs("index", "index.md", [[0, 5]]), [0, 5]);
  assert.deepEqual(toCompletionMatchPairs("index", "index.md", undefined), []);
});

test("carryAnchorField tracks concurrent /carry requests independently across doc edits", () => {
  let state = EditorState.create({
    doc: "line 1\nline 2\nline 3",
    extensions: [carryAnchorField],
  });
  state = state.update({ effects: setCarryAnchor.of({ id: 1, pos: 6 }) }).state;
  state = state.update({ effects: setCarryAnchor.of({ id: 2, pos: 20 }) }).state;

  assert.equal(state.field(carryAnchorField).get(1), 6);
  assert.equal(state.field(carryAnchorField).get(2), 20);

  // First request inserts text at req 1's anchor and clears only id=1.
  state = state.update({
    changes: { from: 6, to: 6, insert: "\n- [ ] task A" },
    effects: setCarryAnchor.of({ id: 1, pos: null }),
  }).state;

  assert.equal(state.field(carryAnchorField).get(1), undefined);
  assert.equal(state.field(carryAnchorField).get(2), 20 + "\n- [ ] task A".length);
});
