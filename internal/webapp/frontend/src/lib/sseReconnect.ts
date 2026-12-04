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
