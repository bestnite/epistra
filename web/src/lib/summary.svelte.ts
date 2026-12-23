import { ApiError, api, type SummaryResult, type SummaryStateResponse } from '$lib/api';
import { currentLocale, localizeApiErrorWithCode, localizeError, t } from '$lib/i18n/index.svelte';
import { isLiveConnected, onLiveConnection, onLiveEvent, type LiveEvent } from '$lib/live';

const POLL_INTERVAL_MS = 1500;

export interface SummaryEntry {
  loaded: boolean;
  available: boolean;
  state: 'idle' | 'running' | 'ready';
  summary?: SummaryResult;
  startedAt?: string;
  error?: string;
  starting: boolean;
  requestError?: string;
}

function emptyEntry(): SummaryEntry {
  return { loaded: false, available: false, state: 'idle', starting: false };
}

const SUMMARY_ERROR_KEYS: Record<string, string> = {
  timeout: 'summary.error.timeout',
  upstream: 'summary.error.upstream',
  invalid_response: 'summary.error.invalid_response',
  unavailable: 'summary.error.unavailable',
  invalid: 'summary.error.invalid'
};

export type SummaryStartOutcome = 'started' | 'needs_config' | 'failed';

export function summaryErrorText(entry?: SummaryEntry | null): string {
  if (!entry) return '';
  if (entry.requestError) return entry.requestError;
  if (!entry.error) return '';
  return t(SUMMARY_ERROR_KEYS[entry.error] ?? 'summary.error.generic');
}

function startErrorText(err: unknown): string {
  if (err instanceof ApiError) {
    const code = (err.title || '').toLowerCase();
    if (code === 'ai_not_configured') return t('summary.error.notConfigured');
    if (code === 'ai_config_invalid') return t('summary.error.configInvalid');
    if (code === 'message_no_content') return t('summary.error.noContent');
    return localizeApiErrorWithCode(err);
  }
  return localizeError(err);
}

class SummaryStore {
  // Summary text lives only in memory; never persist it to web storage.
  entries = $state<Record<string, SummaryEntry>>({});

  private refCount = 0;
  private seq = new Map<string, number>();
  private applied = new Map<string, number>();
  private refreshing = new Map<string, Promise<void>>();
  private refreshAgain = new Set<string>();
  private starting = new Set<string>();
  private pollTimer: ReturnType<typeof setInterval> | null = null;
  private detachEvent: (() => void) | null = null;
  private detachConnection: (() => void) | null = null;

  private ensure(id: string): SummaryEntry {
    if (!this.entries[id]) this.entries[id] = emptyEntry();
    return this.entries[id];
  }

  private patch(id: string, values: Partial<SummaryEntry>): void {
    this.entries[id] = { ...(this.entries[id] ?? emptyEntry()), ...values };
  }

  private nextSeq(id: string): number {
    const next = (this.seq.get(id) ?? 0) + 1;
    this.seq.set(id, next);
    return next;
  }

  private apply(id: string, res: SummaryStateResponse): void {
    const prev = this.entries[id] ?? emptyEntry();
    const clearRequestError = res.state === 'running' || res.state === 'ready' || Boolean(res.error);
    this.entries[id] = {
      ...prev,
      loaded: true,
      available: Boolean(res.available),
      state: res.state,
      summary: res.summary,
      startedAt: res.startedAt,
      error: res.error,
      requestError: clearRequestError ? undefined : prev.requestError
    };
    this.reconcilePolling();
  }

  /**
   * Fetch the authoritative summary state. Concurrent calls for the same id
   * share one request loop and schedule a follow-up fetch instead of racing.
   */
  refresh(id: string): Promise<void> {
    if (!id) return Promise.resolve();
    this.ensure(id);
    const existing = this.refreshing.get(id);
    if (existing) {
      this.refreshAgain.add(id);
      return existing;
    }
    const task = (async () => {
      try {
        while (true) {
          this.refreshAgain.delete(id);
          const gen = this.nextSeq(id);
          try {
            const res = await api.messages.summary(id, currentLocale());
            if (gen >= (this.applied.get(id) ?? 0)) {
              this.applied.set(id, gen);
              this.apply(id, res);
            }
          } catch {
            // Transient GET failures keep the last known state.
          }
          if (!this.refreshAgain.has(id)) break;
        }
      } finally {
        this.refreshing.delete(id);
        this.reconcilePolling();
      }
    })();
    this.refreshing.set(id, task);
    return task;
  }

  /**
   * Start or regenerate a summary. No-op while already running or starting.
   * Returns "needs_config" when the server reports the AI provider is missing
   * or invalid so the caller can route to the AI settings page.
   */
  async start(id: string, force: boolean): Promise<SummaryStartOutcome> {
    if (!id) return 'failed';
    const entry = this.ensure(id);
    if (entry.state === 'running' || entry.starting || this.starting.has(id)) return 'started';
    this.starting.add(id);
    this.patch(id, { starting: true, requestError: undefined });
    const gen = this.nextSeq(id);
    try {
      const res = await api.messages.summarize(id, { uiLocale: currentLocale(), ...(force ? { force: true } : {}) });
      if (gen >= (this.applied.get(id) ?? 0)) {
        this.applied.set(id, gen);
        this.apply(id, res);
      } else {
        // A newer GET already applied; reconcile against the server now that
        // the start completed so a pre-start GET cannot hide the new state.
        void this.refresh(id);
      }
      return 'started';
    } catch (err) {
      const code = err instanceof ApiError ? (err.title || '').toLowerCase() : '';
      const needsConfig = code === 'ai_not_configured' || code === 'ai_config_invalid';
      if (gen >= (this.applied.get(id) ?? 0)) {
        this.patch(id, {
          requestError: startErrorText(err),
          ...(code === 'ai_not_configured' ? { available: false } : {})
        });
      }
      return needsConfig ? 'needs_config' : 'failed';
    } finally {
      this.starting.delete(id);
      this.patch(id, { starting: false });
      this.reconcilePolling();
    }
  }

  /** Clear a client-side start error, e.g. after routing to AI settings. */
  clearRequestError(id: string): void {
    if (this.entries[id]?.requestError) this.patch(id, { requestError: undefined });
  }

  private refreshKnown(): void {
    for (const id of Object.keys(this.entries)) {
      void this.refresh(id);
    }
  }

  private stopPolling(): void {
    if (this.pollTimer !== null) {
      clearInterval(this.pollTimer);
      this.pollTimer = null;
    }
  }

  private reconcilePolling(): void {
    if (this.refCount === 0) {
      this.stopPolling();
      return;
    }
    const anyRunning = Object.values(this.entries).some((entry) => entry.state === 'running');
    // While SSE is connected only running entries need polling as a safety net.
    // Without SSE, also poll known entries so another page's start is noticed.
    const needsPoll = anyRunning || !isLiveConnected();
    if (!needsPoll) {
      this.stopPolling();
      return;
    }
    if (this.pollTimer !== null) return;
    this.pollTimer = setInterval(() => {
      if (this.refCount === 0) {
        this.stopPolling();
        return;
      }
      if (!isLiveConnected()) {
        this.refreshKnown();
      } else {
        const ids = Object.entries(this.entries)
          .filter(([, entry]) => entry.state === 'running')
          .map(([id]) => id);
        if (ids.length === 0) {
          this.stopPolling();
          return;
        }
        for (const id of ids) void this.refresh(id);
      }
    }, POLL_INTERVAL_MS);
  }

  private onVisibility = (): void => {
    if (typeof document !== 'undefined' && document.visibilityState === 'visible') this.refreshKnown();
  };

  private onFocus = (): void => {
    this.refreshKnown();
  };

  private handleLiveEvent = (event: LiveEvent): void => {
    if (event.kind === 'summary-changed') {
      const raw = event.messageId;
      const id = typeof raw === 'string' ? raw : typeof raw === 'number' ? String(raw) : '';
      if (id && this.entries[id]) void this.refresh(id);
    } else if (event.kind === 'ai-config-changed') {
      this.refreshKnown();
    }
  };

  /**
   * Maintain the live subscription while at least one reader is mounted.
   * Returns the release function for the caller's effect cleanup.
   */
  attach(): () => void {
    this.refCount++;
    if (this.refCount === 1) {
      this.detachEvent = onLiveEvent(this.handleLiveEvent);
      this.detachConnection = onLiveConnection((state) => {
        if (state.reconnected) this.refreshKnown();
        this.reconcilePolling();
      });
      if (typeof document !== 'undefined') document.addEventListener('visibilitychange', this.onVisibility);
      if (typeof window !== 'undefined') window.addEventListener('focus', this.onFocus);
    }
    this.reconcilePolling();
    let released = false;
    return () => {
      if (released) return;
      released = true;
      this.refCount = Math.max(0, this.refCount - 1);
      if (this.refCount === 0) {
        this.detachEvent?.();
        this.detachEvent = null;
        this.detachConnection?.();
        this.detachConnection = null;
        if (typeof document !== 'undefined') document.removeEventListener('visibilitychange', this.onVisibility);
        if (typeof window !== 'undefined') window.removeEventListener('focus', this.onFocus);
        this.stopPolling();
      }
    };
  }
}

export const summaryStore = new SummaryStore();
