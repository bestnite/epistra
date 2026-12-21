// Shared same-origin SSE subscription for coarse server hints. Every handler
// refreshes authoritative state from the API; event payloads are hints only.
export interface LiveEvent {
  kind: string;
  id?: number;
  mailboxId?: string;
  reason?: string;
  [key: string]: unknown;
}

export interface LiveConnection {
  connected: boolean;
  reconnected: boolean;
}

type Handler = (event: LiveEvent) => void;
type ConnectionHandler = (state: LiveConnection) => void;

const handlers = new Set<Handler>();
const connectionHandlers = new Set<ConnectionHandler>();
let source: EventSource | null = null;
let retryTimer: ReturnType<typeof setTimeout> | null = null;
let connected = false;
let lostConnection = false;
let retryDelay = 1500;

function notifyConnection(reconnected: boolean): void {
  for (const handler of Array.from(connectionHandlers)) {
    try {
      handler({ connected, reconnected });
    } catch {
      // One failing listener must not block the others.
    }
  }
}

function scheduleConnect(): void {
  if (source || retryTimer || handlers.size === 0 || typeof window === 'undefined' || !('EventSource' in window)) return;
  retryTimer = setTimeout(() => {
    retryTimer = null;
    open();
  }, retryDelay);
  retryDelay = Math.min(30_000, retryDelay * 2);
}

function open(): void {
  if (source || retryTimer || handlers.size === 0 || typeof window === 'undefined' || !('EventSource' in window)) return;
  try {
    source = new EventSource('/api/events', { withCredentials: true });
  } catch {
    source = null;
    lostConnection = true;
    scheduleConnect();
    return;
  }
  const stream = source;
  stream.onopen = () => {
    if (stream !== source) return;
    retryDelay = 1500;
    const reconnected = lostConnection;
    lostConnection = false;
    connected = true;
    notifyConnection(reconnected);
  };
  stream.onmessage = (message) => {
    if (stream !== source) return;
    let parsed: LiveEvent;
    try {
      parsed = JSON.parse(message.data) as LiveEvent;
    } catch {
      return;
    }
    if (!parsed || typeof parsed.kind !== 'string') return;
    for (const handler of handlers) {
      try {
        handler(parsed);
      } catch {
        // One failing handler must not stop the others.
      }
    }
  };
  stream.onerror = () => {
    if (stream !== source) return;
    stream.close();
    source = null;
    lostConnection = true;
    if (connected) {
      connected = false;
      notifyConnection(false);
    }
    scheduleConnect();
  };
}

function closeIfUnused(): void {
  if (handlers.size > 0) return;
  retryDelay = 1500;
  if (retryTimer) clearTimeout(retryTimer);
  retryTimer = null;
  if (source) {
    source.close();
    source = null;
  }
  connected = false;
  lostConnection = false;
}

export function isLiveConnected(): boolean {
  return connected;
}

export function onLiveConnection(handler: ConnectionHandler): () => void {
  connectionHandlers.add(handler);
  return () => {
    connectionHandlers.delete(handler);
  };
}

export function onLiveEvent(handler: Handler): () => void {
  handlers.add(handler);
  open();
  return () => {
    handlers.delete(handler);
    closeIfUnused();
  };
}
