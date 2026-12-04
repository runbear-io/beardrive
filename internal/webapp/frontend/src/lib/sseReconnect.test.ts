import test from "node:test";
import assert from "node:assert/strict";
import { computeSseBackoffMs, createEventStreamController, type SseLike } from "./sseReconnect.ts";

class FakeEventSource implements SseLike {
  readyState = 0; // CONNECTING
  onopen: (() => void) | null = null;
  onmessage: ((e: { data: string }) => void) | null = null;
  onerror: (() => void) | null = null;
  closedCalls = 0;
  listeners: Record<string, (() => void)[]> = {};

  addEventListener(type: string, listener: () => void) {
    (this.listeners[type] ??= []).push(listener);
  }
  close() {
    this.closedCalls++;
    this.readyState = 2;
  }
  emitOpen(withCursor = true) {
    this.readyState = 1;
    if (withCursor) {
      for (const fn of this.listeners["cursor"] ?? []) fn();
    }
    this.onopen?.();
  }
  emitClosedError() {
    this.readyState = 2; // EventSource.CLOSED (e.g. HTTP 503)
    this.onerror?.();
  }
}

test("computeSseBackoffMs caps at 30s band with jitter", () => {
  assert.equal(computeSseBackoffMs(0, 0), 1500);
  assert.equal(computeSseBackoffMs(0, 1), 2500);
  assert.equal(computeSseBackoffMs(1, 0.5), 4000);
  assert.equal(computeSseBackoffMs(10, 0), 22_500);
  assert.equal(computeSseBackoffMs(10, 1), 37_500);
});

test("createEventStreamController recovers on 503 CLOSED error and resets backoff after open", () => {
  const created: FakeEventSource[] = [];
  const scheduled: { id: number; ms: number; fn: () => void }[] = [];
  let nextID = 1;
  let resyncs = 0;
  const ctrl = createEventStreamController({
    create: () => {
      const s = new FakeEventSource();
      created.push(s);
      return s;
    },
    onFrame: () => {},
    onResync: () => {
      resyncs++;
    },
    rand: () => 0.5, // midpoint -> exact 2000ms, 4000ms
    timers: {
      setTimeout: (fn, ms) => {
        const id = nextID++;
        scheduled.push({ id, ms, fn });
        return id;
      },
      clearTimeout: (id) => {
        const idx = scheduled.findIndex((s) => s.id === id);
        if (idx >= 0) scheduled.splice(idx, 1);
      },
    },
  });

  ctrl.start();
  assert.equal(created.length, 1);
  created[0].emitClosedError();
  assert.equal(created[0].closedCalls, 1);
  assert.equal(scheduled.length, 1);
  assert.equal(scheduled[0].ms, 2000);

  // Simulate timer firing -> second connection also 503s -> backoff doubles to 4000ms.
  scheduled.shift()!.fn();
  assert.equal(created.length, 2);
  created[1].emitClosedError();
  assert.equal(scheduled.length, 1);
  assert.equal(scheduled[0].ms, 4000);

  // Simulate timer firing -> third connection opens cleanly (resync triggers and backoff resets).
  scheduled.shift()!.fn();
  assert.equal(created.length, 3);
  created[2].emitOpen(true);
  assert.equal(resyncs, 1);

  // Subsequent automatic browser reopen on the same EventSource (e.g. streamMaxAge
  // rotation with cursor support) must not trigger another redundant full resync.
  created[2].emitOpen(true);
  assert.equal(resyncs, 1);

  created[2].emitClosedError();
  assert.equal(scheduled[0].ms, 2000);
  ctrl.stop();
  assert.equal(scheduled.length, 0);
});
