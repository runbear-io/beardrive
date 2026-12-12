import { test } from "node:test";
import assert from "node:assert/strict";
import type { Org } from "../api/types.ts";
import { inviteLink, shouldPromptInvite, inviteDismissed, dismissInvite } from "./invite.ts";

const org = (role: string, n: number): Org => ({
  id: "o1",
  name: "Acme",
  role,
  manage_url: "",
  members: Array.from({ length: n }, (_, i) => ({ email: `u${i}@x.io`, role: i ? "member" : "owner" })),
});

test("solo owner after first sync sees the prompt", () => {
  assert.equal(shouldPromptInvite(org("owner", 1), true, false), true);
});

test("no prompt before first sync, after dismiss, for members, or with a teammate", () => {
  assert.equal(shouldPromptInvite(org("owner", 1), false, false), false);
  assert.equal(shouldPromptInvite(org("owner", 1), true, true), false);
  assert.equal(shouldPromptInvite(org("member", 1), true, false), false);
  assert.equal(shouldPromptInvite(org("owner", 2), true, false), false);
  assert.equal(shouldPromptInvite(null, true, false), false);
});

test("invite link carries the project hint", () => {
  assert.equal(inviteLink("https://hub.example/join/abc123", "p-1"), "https://hub.example/join/abc123?p=p-1");
});

test("dismissal degrades to not-dismissed without storage", () => {
  assert.equal(inviteDismissed("p-1"), false); // node has no localStorage
  dismissInvite("p-1"); // must not throw
});
