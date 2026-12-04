import test from "node:test";
import assert from "node:assert/strict";
import {
  computeSseBackoffMs,
  createEventStreamController,
  createLeaderStreamCoordinator,
  type LockManagerLike,
  type SseLike,
} from "./sseReconnect.ts";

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

function createFakeLockManager(): LockManagerLike & { holder(): number | null } {
  let owner: number | null = null;
  let nextId = 1;
  const waiters: {
    id: number;
    aborted: boolean;
    grant: () => void;
    reject: (err: Error) => void;
  }[] = [];

  const grantNext = () => {
    while (owner === null && waiters.length > 0) {
      const next = waiters.shift()!;
      if (next.aborted) continue;
      owner = next.id;
      next.grant();
      return;
    }
  };

  return {
    holder: () => owner,
    request(_name, options, callback) {
      if (options.signal?.aborted) {
        return Promise.reject(new DOMException("Aborted", "AbortError"));
      }
      if (options.ifAvailable) {
        if (owner !== null) {
          return Promise.resolve(callback(null));
        }
        const id = nextId++;
        owner = id;
        return Promise.resolve(callback({ name: _name })).finally(() => {
          if (owner === id) owner = null;
          grantNext();
        });
      }
      return new Promise((resolve, reject) => {
        const id = nextId++;
        const entry = {
          id,
          aborted: false,
          grant: () => {
            Promise.resolve(callback({ name: _name }))
              .then(resolve, reject)
              .finally(() => {
                if (owner === id) owner = null;
                grantNext();
              });
          },
          reject,
        };
        options.signal?.addEventListener("abort", () => {
          entry.aborted = true;
          reject(new DOMException("Aborted", "AbortError"));
        });
        waiters.push(entry);
        grantNext();
      });
    },
  };
}

test("createLeaderStreamCoordinator releases leadership on BFCache pagehide and resyncs on pageshow", async () => {
  const locks = createFakeLockManager();
  const makeTab = () => {
    const starts: boolean[] = [];
    const created: FakeEventSource[] = [];
    let localResyncs = 0;
    const controller = createEventStreamController({
      create: () => {
        const es = new FakeEventSource();
        created.push(es);
        return es;
      },
      onFrame: () => {},
      onResync: () => {},
    });
    const origStart = controller.start;
    controller.start = (resync = false) => {
      starts.push(resync);
      origStart(resync);
    };
    const coord = createLeaderStreamCoordinator({
      key: "bdrive:events:/api/p/p1/",
      controller,
      onLocalResync: () => {
        localResyncs++;
      },
      locks,
      hasBroadcastChannel: true,
    });
    return {
      coord,
      starts,
      created,
      get localResyncs() {
        return localResyncs;
      },
    };
  };

  const tabA = makeTab();
  const tabB = makeTab();
  tabA.coord.start();
  await Promise.resolve();
  assert.equal(tabA.starts.length, 1);
  assert.notEqual(locks.holder(), null);

  tabB.coord.start();
  await Promise.resolve();
  assert.equal(tabB.starts.length, 0);

  // Leader enters BFCache: must close EventSource, demote, and release Web Lock so Tab B takes over.
  const firstHolder = locks.holder();
  tabA.coord.onPageHide(true);
  await new Promise((r) => setTimeout(r, 0));
  assert.equal(tabA.created[0].closedCalls, 1);
  assert.equal(tabB.starts.length, 1);
  assert.equal(tabB.starts[0], true);
  assert.notEqual(locks.holder(), firstHolder);

  // While Tab B still holds the lock, online events on suspended/follower Tab A must not open EventSource.
  tabA.coord.onOnline();
  assert.equal(tabA.created.length, 1);

  // Restoring Tab A from BFCache performs a local catch-up resync and rejoins election without stealing Tab B's stream.
  tabA.coord.onPageShow(true);
  await Promise.resolve();
  assert.equal(tabA.localResyncs, 1);
  assert.equal(tabA.created.length, 1);

  // Online event while Tab A is waiting as follower still must not open a duplicate EventSource.
  tabA.coord.onOnline();
  assert.equal(tabA.created.length, 1);

  // Once Tab B closes, Tab A is promoted to leader and connects SSE with resyncOnOpen=true.
  tabB.coord.stop();
  await new Promise((r) => setTimeout(r, 0));
  assert.equal(tabA.starts.length, 2);
  assert.equal(tabA.starts[1], true);
  assert.equal(tabA.created.length, 2);

  tabA.coord.stop();
});
