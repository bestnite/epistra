import { ApiError, api, type SummaryResult, type SummaryStateResponse } from '$lib/api';
import { currentLocale, localizeApiErrorWithCode, localizeError, t } from '$lib/i18n/index.svelte';
import { isLiveConnected, onLiveConnection, onLiveEvent, type LiveEvent } from '$lib/live';

const POLL_INTERVAL_MS = 1500;
const MAX_OFFLINE_POLL_MS = 30_000;
const ACTIVE_WINDOW_MS = 120_000;
const POLL_ACTIVE_LIMIT = 4;
const FOCUS_REFRESH_LIMIT = 3;
const ENTRY_TTL_MS = 10 * 60_000;
const MAX_KNOWN_ENTRIES = 100;
const PROTECTED_RECENT = 5;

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
  private pollTimer: ReturnType<typeof setTimeout> | null = null;
  private scheduledPollDelay: number | null = null;
  private offlineDelay = POLL_INTERVAL_MS;
  private lastActivity = new Map<string, number>();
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

  private noteActivity(id: string): void {
    this.lastActivity.set(id, Date.now());
    this.offlineDelay = POLL_INTERVAL_MS;
    this.pruneEntries();
  }

  private runningIds(): string[] {
    return Object.keys(this.entries).filter((id) => this.entries[id]?.state === 'running');
  }

  private recentIds(limit: number): string[] {
    return Object.keys(this.entries)
      .sort((a, b) => (this.lastActivity.get(b) ?? 0) - (this.lastActivity.get(a) ?? 0))
      .slice(0, limit);
  }

  private activePollIds(): string[] {
    const cutoff = Date.now() - ACTIVE_WINDOW_MS;
    return Object.keys(this.entries)
      .filter((id) => (this.lastActivity.get(id) ?? 0) >= cutoff)
      .sort((a, b) => (this.lastActivity.get(b) ?? 0) - (this.lastActivity.get(a) ?? 0))
      .slice(0, POLL_ACTIVE_LIMIT);
  }

  private pruneEntries(): void {
    const ids = Object.keys(this.entries);
    if (ids.length === 0) return;
    const protectedIds = new Set<string>([
      ...this.runningIds(),
      ...this.starting,
      ...this.refreshing.keys(),
      ...this.recentIds(PROTECTED_RECENT)
    ]);
    const now = Date.now();
    const remove = (id: string): void => {
      delete this.entries[id];
      this.lastActivity.delete(id);
      this.seq.delete(id);
      this.applied.delete(id);
      this.refreshAgain.delete(id);
    };
    for (const id of ids) {
      if (protectedIds.has(id)) continue;
      if (now - (this.lastActivity.get(id) ?? 0) > ENTRY_TTL_MS) remove(id);
    }
    const remaining = Object.keys(this.entries);
    if (remaining.length > MAX_KNOWN_ENTRIES) {
      const candidates = remaining
        .filter((id) => !protectedIds.has(id))
        .sort((a, b) => (this.lastActivity.get(a) ?? 0) - (this.lastActivity.get(b) ?? 0));
      for (const id of candidates.slice(0, remaining.length - MAX_KNOWN_ENTRIES)) remove(id);
    }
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
    return this.requestRefresh(id, true);
  }

  private requestRefresh(id: string, touch: boolean): Promise<void> {
    if (!id) return Promise.resolve();
    this.ensure(id);
    if (touch) this.noteActivity(id);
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
            const res = await api.messages.summary(id);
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
    this.noteActivity(id);
    if (entry.state === 'running' || entry.starting || this.starting.has(id)) {
      this.reconcilePolling();
      return 'started';
    }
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

  private stopPolling(): void {
    if (this.pollTimer !== null) {
      clearTimeout(this.pollTimer);
      this.pollTimer = null;
    }
    this.scheduledPollDelay = null;
  }

  private isHidden(): boolean {
    return typeof document !== 'undefined' && document.visibilityState === 'hidden';
  }

  private schedulePoll(delay: number): void {
    if (this.pollTimer !== null) {
      if (this.scheduledPollDelay !== null && this.scheduledPollDelay <= delay) return;
      this.stopPolling();
    }
    this.scheduledPollDelay = delay;
    this.pollTimer = setTimeout(this.pollOnce, delay);
  }

  private reconcilePolling(): void {
    if (this.refCount === 0 || this.isHidden()) {
      this.stopPolling();
      return;
    }
    const running = this.runningIds();
    const offline = !isLiveConnected();
    const background = offline && running.length === 0 ? this.activePollIds() : [];
    // While SSE is connected only running entries need polling as a safety net.
    // Without SSE, poll only running or recently active entries with backoff.
    if (running.length === 0 && background.length === 0) {
      this.stopPolling();
      return;
    }
    this.schedulePoll(running.length > 0 ? POLL_INTERVAL_MS : this.offlineDelay);
  }

  private pollOnce = (): void => {
    this.pollTimer = null;
    this.scheduledPollDelay = null;
    if (this.refCount === 0 || this.isHidden()) return;
    const connected = isLiveConnected();
    const running = this.runningIds();
    let targets: string[] = running;
    if (!connected && running.length === 0) {
      targets = this.activePollIds();
      this.offlineDelay = Math.min(MAX_OFFLINE_POLL_MS, this.offlineDelay * 2);
    }
    this.pruneEntries();
    for (const id of targets) void this.requestRefresh(id, false);
    this.reconcilePolling();
  };

  private refreshNecessary(): void {
    const ids = new Set<string>([...this.runningIds(), ...this.recentIds(FOCUS_REFRESH_LIMIT)]);
    for (const id of ids) void this.requestRefresh(id, false);
  }

  private onVisibility = (): void => {
    if (this.isHidden()) {
      this.stopPolling();
      return;
    }
    this.offlineDelay = POLL_INTERVAL_MS;
    this.refreshNecessary();
    this.reconcilePolling();
  };

  private onFocus = (): void => {
    if (this.isHidden()) return;
    this.offlineDelay = POLL_INTERVAL_MS;
    this.refreshNecessary();
    this.reconcilePolling();
  };

  private handleLiveEvent = (event: LiveEvent): void => {
    if (event.kind === 'summary-changed') {
      const raw = event.messageId;
      const id = typeof raw === 'string' ? raw : typeof raw === 'number' ? String(raw) : '';
      if (id && this.entries[id]) void this.requestRefresh(id, false);
    } else if (event.kind === 'ai-config-changed') {
      this.refreshNecessary();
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
        this.offlineDelay = POLL_INTERVAL_MS;
        if (state.reconnected) this.refreshNecessary();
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
        this.offlineDelay = POLL_INTERVAL_MS;
        this.pruneEntries();
      }
    };
  }
}

export const summaryStore = new SummaryStore();
