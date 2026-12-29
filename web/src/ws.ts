import { applyBlock, applyHello, applyPendingBatch, applyStats, store } from "./store";
import type { WsEvent } from "./types";

// The live stream carries the whole mempool, so the socket is only open while
// someone is plausibly watching: a live page, in a visible tab, with recent
// input. Everything else uses plain REST calls.

/** Keep the socket this long after leaving, so quick tab/page flips don't reconnect. */
const LINGER_MS = 15_000;
/** Disconnect after this long without any user input. */
const IDLE_MS = 15 * 60_000;

let sock: WebSocket | null = null;
let backoff = 1000;
let reconnectTimer: number | undefined;
let lingerTimer: number | undefined;
let idleTimer: number | undefined;
let livePage = false;

function wsURL(): string {
  // Explicit override baked in at build time.
  if (import.meta.env.VITE_WS_URL) return import.meta.env.VITE_WS_URL;

  // Otherwise derive from the REST base when it points at another origin,
  // falling back to the page origin (same-origin / dev-proxy default).
  const apiBase = import.meta.env.VITE_API_BASE;
  const origin = apiBase && /^https?:\/\//i.test(apiBase) ? new URL(apiBase) : location;
  const proto = origin.protocol === "https:" ? "wss" : "ws";
  return `${proto}://${origin.host}/ws`;
}

function wanted(): boolean {
  return livePage && !document.hidden && !store.idle;
}

function connect() {
  clearTimeout(reconnectTimer);
  if (sock) return;
  const s = new WebSocket(wsURL());
  sock = s;

  s.onopen = () => {
    if (sock !== s) return;
    store.connected = true;
    backoff = 1000;
  };

  s.onmessage = (ev) => {
    if (sock !== s) return;
    let msg: WsEvent;
    try {
      msg = JSON.parse(ev.data);
    } catch {
      return;
    }
    switch (msg.t) {
      case "hello":
        applyHello(msg.chainId, msg.head, msg.gas, msg.recentBlocks ?? [], msg.txs ?? []);
        break;
      case "pending_batch":
        applyPendingBatch(msg.txs ?? []);
        break;
      case "block":
        applyBlock(msg.block, msg.minedHashes ?? [], msg.gas);
        break;
      case "stats":
        applyStats(msg);
        break;
    }
  };

  s.onclose = () => {
    if (sock !== s) return; // closed on purpose by disconnect()
    sock = null;
    store.connected = false;
    if (wanted()) scheduleReconnect();
  };
  s.onerror = () => s.close();
}

function disconnect() {
  clearTimeout(reconnectTimer);
  const s = sock;
  sock = null;
  store.connected = false;
  s?.close();
}

function scheduleReconnect() {
  clearTimeout(reconnectTimer);
  reconnectTimer = window.setTimeout(connect, backoff);
  backoff = Math.min(backoff * 2, 30_000);
}

/** Open or close the socket to match wanted(). */
function sync() {
  clearTimeout(lingerTimer);
  if (wanted()) {
    if (!sock) {
      backoff = 1000;
      connect();
    }
    return;
  }
  clearTimeout(reconnectTimer);
  if (store.idle) disconnect();
  else lingerTimer = window.setTimeout(disconnect, LINGER_MS);
}

function goIdle() {
  store.idle = true;
  sync();
}

let lastInput = 0;
function onInput() {
  const now = Date.now();
  if (!store.idle && now - lastInput < 1000) return; // pointermove is chatty
  lastInput = now;
  clearTimeout(idleTimer);
  idleTimer = window.setTimeout(goIdle, IDLE_MS);
  if (store.idle) {
    store.idle = false;
    sync();
  }
}

/** Tell the stream whether the current page shows live data. */
export function setLivePage(live: boolean) {
  livePage = live;
  sync();
}

export function initLiveStream() {
  document.addEventListener("visibilitychange", () => {
    if (!document.hidden) onInput(); // coming back to the tab counts as activity
    sync();
  });
  for (const ev of ["pointermove", "pointerdown", "keydown", "wheel", "touchstart"]) {
    window.addEventListener(ev, onInput, { passive: true });
  }
  onInput();
}
