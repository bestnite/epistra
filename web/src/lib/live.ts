// Shared same-origin SSE subscription for coarse server hints. Every handler
// refreshes authoritative state from the API; event payloads are hints only.
export interface LiveEvent {
  kind: string;
  id?: number;
  mailboxId?: string;
  reason?: string;
  [key: string]: unknown;
}

type Handler = (event: LiveEvent) => void;

const handlers = new Set<Handler>();
let source: EventSource | null = null;
let retryTimer: ReturnType<typeof setTimeout> | null = null;

function scheduleConnect(): void {
  if (source || retryTimer || handlers.size === 0 || typeof window === 'undefined' || !('EventSource' in window)) return;
  retryTimer = setTimeout(() => {
    retryTimer = null;
    open();
  }, 1500);
}

function open(): void {
  if (source || handlers.size === 0 || typeof window === 'undefined' || !('EventSource' in window)) return;
  try {
    source = new EventSource('/api/events', { withCredentials: true });
  } catch {
    source = null;
    scheduleConnect();
    return;
  }
  source.onmessage = (message) => {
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
  source.onerror = () => {
    if (source && source.readyState === EventSource.CLOSED) {
      source.close();
      source = null;
      scheduleConnect();
    }
  };
}

function closeIfUnused(): void {
  if (handlers.size > 0) return;
  if (retryTimer) clearTimeout(retryTimer);
  retryTimer = null;
  if (source) {
    source.close();
    source = null;
  }
}

export function onLiveEvent(handler: Handler): () => void {
  handlers.add(handler);
  open();
  return () => {
    handlers.delete(handler);
    closeIfUnused();
  };
}
