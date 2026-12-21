// Cross-tab notification that a manual sync was just requested. The server
// remains the source of truth for running state and progress; this only lets
// open pages refresh their state without waiting for the idle poll.
const CHANNEL_NAME = 'mail.sync';
const TAB_ID =
  typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function'
    ? crypto.randomUUID()
    : `${Date.now().toString(36)}-${Math.random().toString(36).slice(2)}`;

const handlers = new Set<() => void>();
let channel: BroadcastChannel | null = null;

function dispatch(): void {
  for (const handler of Array.from(handlers)) {
    try {
      handler();
    } catch {
      // One failing listener must not block the others.
    }
  }
}

function ensureChannel(): void {
  if (channel || typeof BroadcastChannel === 'undefined') return;
  try {
    const next = new BroadcastChannel(CHANNEL_NAME);
    next.onmessage = (event) => {
      if (event.data?.type !== 'started' || event.data?.origin === TAB_ID) return;
      dispatch();
    };
    channel = next;
  } catch {
    channel = null;
  }
}

export function announceSyncStarted(): void {
  // Notify this tab synchronously; BroadcastChannel only reaches other tabs
  // (and the shared channel ignores its own echoed message).
  dispatch();
  try {
    const sender = new BroadcastChannel(CHANNEL_NAME);
    sender.postMessage({ type: 'started', at: Date.now(), origin: TAB_ID });
    sender.close();
  } catch {
    // BroadcastChannel is unavailable; local listeners and polling still work.
  }
}

export function onSyncStarted(handler: () => void): () => void {
  handlers.add(handler);
  ensureChannel();
  return () => {
    handlers.delete(handler);
    if (handlers.size === 0 && channel) {
      channel.close();
      channel = null;
    }
  };
}
