// SSE reconnection backoff with jitter (2s -> 4s -> 8s -> 16s -> 30s cap).
export function computeSseBackoffMs(attempt: number, rand = Math.random()): number {
  const step = Math.max(0, Math.floor(attempt));
  const base = Math.min(30_000, 2000 * 2 ** Math.min(step, 10));
  const clampedRand = Math.min(1, Math.max(0, rand));
  return Math.round(base * (0.75 + 0.5 * clampedRand));
}

export interface SseLike {
  readyState: number;
  onopen: ((ev: any) => any) | null;
  onmessage: ((ev: any) => any) | null;
  onerror: ((ev: any) => any) | null;
  addEventListener(type: string, listener: (ev: any) => any): void;
  close(): void;
}

export interface ReconnectTimers {
  setTimeout(fn: () => void, ms: number): number;
  clearTimeout(id: number): void;
}

export interface ReconnectControllerOpts {
  create: () => SseLike;
  onFrame: (raw: string) => void;
  onResync: () => void;
  timers?: ReconnectTimers;
  closedState?: number;
  rand?: () => number;
}

/**
 * Manages an EventSource lifecycle including cursor tracking, resync on
 * reconnect when the server lacks cursor frames, and exponential backoff
 * recovery when the browser transitions EventSource.readyState to CLOSED
 * (for example after HTTP 503).
 */
export function createEventStreamController(opts: ReconnectControllerOpts) {
  const timers: ReconnectTimers = opts.timers ?? {
    setTimeout: (fn, ms) => globalThis.setTimeout(fn, ms) as unknown as number,
    clearTimeout: (id) => globalThis.clearTimeout(id),
  };
  const closedState = opts.closedState ?? 2; // EventSource.CLOSED
  const rand = opts.rand ?? Math.random;

  let es: SseLike | null = null;
  let timer: number | null = null;
  let retryAttempt = 0;
  let opened = false;
  let disposed = false;
  let paused = false;
  let leading = false;

  const clearTimer = () => {
    if (timer !== null) {
      timers.clearTimeout(timer);
      timer = null;
    }
  };

  const scheduleReconnect = () => {
    if (disposed || paused || !leading || timer !== null) return;
    const delay = computeSseBackoffMs(retryAttempt++, rand());
    timer = timers.setTimeout(() => {
      timer = null;
      if (!disposed && !paused && leading) connect(true);
    }, delay);
  };

  const connect = (resyncOnOpen = false) => {
    if (disposed || paused) return;
    clearTimer();
    es?.close();
    const cur = opts.create();
    es = cur;
    let serverSupportsCursor = false;
    let pendingResync = resyncOnOpen;
    cur.addEventListener("cursor", () => {
      serverSupportsCursor = true;
    });
    cur.onopen = () => {
      if (es !== cur || disposed || paused) return;
      retryAttempt = 0;
      clearTimer();
      const shouldResync = (opened && !serverSupportsCursor) || pendingResync;
      pendingResync = false;
      if (shouldResync) {
        opts.onResync();
      }
      opened = true;
    };
    cur.onmessage = (e) => {
      if (es !== cur || disposed || paused) return;
      opts.onFrame(e.data);
    };
    cur.onerror = () => {
      // Browser EventSource stops retrying on HTTP 503 / proxy rejection
      // (readyState === CLOSED). Close cleanly and schedule jittered backoff.
      if (es === cur && cur.readyState === closedState) {
        cur.close();
        es = null;
        scheduleReconnect();
      }
    };
  };

  return {
    start(resyncOnOpen = false) {
      leading = true;
      paused = false;
      connect(resyncOnOpen);
    },
    pause() {
      paused = true;
      clearTimer();
      es?.close();
      es = null;
    },
    demote() {
      leading = false;
      paused = true;
      clearTimer();
      es?.close();
      es = null;
    },
    resume() {
      if (disposed || !paused) return;
      paused = false;
      retryAttempt = 0;
      if (leading) connect(true);
    },
    onOnline() {
      if (disposed || paused || !leading) return;
      if (!es || es.readyState === closedState) {
        retryAttempt = 0;
        clearTimer();
        connect(true);
      }
    },
    stop() {
      disposed = true;
      clearTimer();
      es?.close();
      es = null;
    },
    get current() {
      return es;
    },
  };
}

export interface LockManagerLike {
  request(
    name: string,
    options: { ifAvailable?: boolean; signal?: AbortSignal },
    callback: (lock: unknown) => any,
  ): Promise<unknown>;
}

export interface StreamControllerLike {
  start(resyncOnOpen?: boolean): void;
  pause(): void;
  resume(): void;
  demote(): void;
  stop(): void;
  onOnline(): void;
}

export interface LeaderStreamCoordinatorOpts {
  key: string;
  controller: StreamControllerLike;
  onLocalResync: () => void;
  locks?: LockManagerLike | null;
  hasBroadcastChannel?: boolean;
}

/**
 * Coordinates SSE Web Lock leadership across BFCache transitions (`pagehide` /
 * `pageshow`) so a frozen leader tab steps down instead of blocking other tabs
 * from streaming updates, and triggers a catch-up resync upon restoration.
 */
export function createLeaderStreamCoordinator(opts: LeaderStreamCoordinatorOpts) {
  const multiTab = !!opts.locks && !!opts.hasBroadcastChannel;
  let release: (() => void) | null = null;
  let giveUp: AbortController | null = null;
  let done = false;
  let suspended = false;
  let gen = 0;

  const stepDownLock = () => {
    gen++;
    giveUp?.abort();
    giveUp = null;
    const rel = release;
    release = null;
    rel?.();
  };

  const electLeader = (resyncOnAcquire: boolean) => {
    if (!multiTab || done || suspended || giveUp) return;
    const ac = new AbortController();
    giveUp = ac;
    const myGen = gen;

    const holdLeadership = (promoted: boolean) =>
      new Promise<void>((resolve) => {
        if (done || suspended || myGen !== gen || ac.signal.aborted) {
          resolve();
          return;
        }
        release = () => {
          release = null;
          resolve();
        };
        opts.controller.start(promoted || resyncOnAcquire);
      });

    opts.locks!
      .request(`${opts.key}:leader`, { ifAvailable: true }, (lock) => {
        if (done || suspended || myGen !== gen || ac.signal.aborted) return;
        if (lock) return holdLeadership(false);
        return opts.locks!.request(
          `${opts.key}:leader`,
          { signal: ac.signal },
          () => holdLeadership(true),
        );
      })
      .catch(() => {})
      .finally(() => {
        if (giveUp === ac) giveUp = null;
      });
  };

  const stop = () => {
    done = true;
    stepDownLock();
    opts.controller.stop();
  };

  return {
    start() {
      if (multiTab) electLeader(false);
      else opts.controller.start();
    },
    onPageHide(persisted: boolean) {
      if (!persisted) {
        stop();
        return;
      }
      suspended = true;
      if (multiTab) {
        stepDownLock();
        opts.controller.demote();
      } else {
        opts.controller.pause();
      }
    },
    onPageShow(persisted: boolean) {
      if (!persisted || done) return;
      suspended = false;
      opts.onLocalResync();
      if (multiTab) electLeader(true);
      else opts.controller.resume();
    },
    onOnline() {
      opts.controller.onOnline();
    },
    stop,
  };
}
