import { test } from "node:test";
import assert from "node:assert/strict";
import type { Org } from "../api/types.ts";
import { inviteLink, orgOf, shouldPromptInvite, inviteDismissed, dismissInvite, teammateCanSee } from "./invite.ts";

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

test("prompt waits for the project default and skips invite-only projects", () => {
  assert.equal(teammateCanSee(undefined), false);
  assert.equal(teammateCanSee("none"), false);
  assert.equal(teammateCanSee("read"), true);
  assert.equal(teammateCanSee("write"), true);
});

const withStorage = (store: Storage | undefined, fn: () => void) => {
  const prev = Object.getOwnPropertyDescriptor(globalThis, "localStorage");
  Object.defineProperty(globalThis, "localStorage", { value: store, configurable: true });
  try {
    fn();
  } finally {
    if (prev) Object.defineProperty(globalThis, "localStorage", prev);
    else delete (globalThis as { localStorage?: Storage }).localStorage;
  }
};

test("dismissal is remembered per project", () => {
  const m = new Map<string, string>();
  const store = {
    getItem: (k: string) => m.get(k) ?? null,
    setItem: (k: string, v: string) => void m.set(k, v),
  } as unknown as Storage;
  withStorage(store, () => {
    assert.equal(inviteDismissed("p-1"), false);
    dismissInvite("p-1");
    assert.equal(inviteDismissed("p-1"), true);
    assert.equal(inviteDismissed("p-2"), false);
  });
});

test("dismissal degrades to not-dismissed when storage throws", () => {
  const boom = () => {
    throw new Error("denied");
  };
  withStorage({ getItem: boom, setItem: boom } as unknown as Storage, () => {
    dismissInvite("p-1"); // must not throw
    assert.equal(inviteDismissed("p-1"), false);
  });
});

test("org by project id on the hub; sole org on the Mac app, where projects carry none", () => {
  const a = org("owner", 1);
  const b = { ...a, id: "o2" };
  assert.equal(orgOf([a, b], "o2"), b);
  assert.equal(orgOf([a], "missing"), undefined);
  assert.equal(orgOf([a], undefined), a);
  assert.equal(orgOf([a, b], undefined), undefined);
  assert.equal(orgOf(undefined, undefined), undefined);
  assert.equal(orgOf([a], undefined, true), undefined); // mount on another hub
});
