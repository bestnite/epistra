import { api, type StatusResponse } from '$lib/api';
import { onLiveEvent } from '$lib/live';
import { onSyncStarted } from '$lib/sync-bus';

const ACTIVE_POLL_MS = 2000;
const IDLE_POLL_MS = 15000;
const LIVE_COALESCE_MS = 1000;

// statusHasActiveWork mirrors the states the UI needs to poll while they are
// changing: a running sync/rebuild, an active archive, header-index progress,
// or a mailbox still waiting for its initial baseline.
export function statusHasActiveWork(status: StatusResponse | null): boolean {
  if (!status) return false;
  return (status.mailboxes || []).some((m) => {
    if (m.running || m.progress) return true;
    const archiveStatus = m.archive?.status;
    if (archiveStatus === 'enumerating' || archiveStatus === 'running' || archiveStatus === 'paused' || archiveStatus === 'failed') {
      return true;
    }
    if (m.headerIndex?.status === 'indexing') return true;
    return Boolean(
      !status.workersPaused &&
        m.state === 'active' &&
        !m.lastError &&
        (m.initialSync || !m.lastSuccessAt)
    );
  });
}

class StatusStore {
  current = $state<StatusResponse | null>(null);
  loading = $state(false);
  lastError = $state<unknown>(null);

  private retainCount = 0;
  private stopLive: (() => void) | null = null;
  private stopSync: (() => void) | null = null;
  private onVisibility: (() => void) | null = null;
  private pollTimer: ReturnType<typeof setTimeout> | null = null;
  private liveTimer: ReturnType<typeof setTimeout> | null = null;
  private liveDueAt = 0;
  private inFlight: Promise<StatusResponse> | null = null;
  private followUp: Promise<StatusResponse> | null = null;
  private dirty = false;
  private lastStartAt = 0;

  retain(): () => void {
    this.retainCount += 1;
    if (this.retainCount === 1) this.activate();
    let released = false;
    return () => {
      if (released) return;
      released = true;
      this.retainCount = Math.max(0, this.retainCount - 1);
      if (this.retainCount === 0) this.deactivate();
    };
  }

  // refresh shares an in-flight request. With fresh=true it queues at most one
  // follow-up request after the current one finishes, so an action's result is
  // observed without ever overlapping requests.
  refresh(opts: { fresh?: boolean } = {}): Promise<StatusResponse> {
    if (!this.inFlight) return this.startRequest();
    if (!opts.fresh) return this.inFlight;
    if (!this.followUp) {
      const current = this.inFlight;
      this.followUp = current
        .catch(() => null)
        .then(() => {
          this.followUp = null;
          return this.startRequest();
        });
    }
    return this.followUp;
  }

  private activate(): void {
    this.stopLive = onLiveEvent((event) => {
      if (event.kind !== 'mailbox-changed') return;
      const reason = typeof event.reason === 'string' ? event.reason : '';
      // Progress events arrive per page/job and are coalesced into at most one
      // refresh per second; terminal/state-change events refresh immediately.
      this.markDirty(!reason.endsWith('-progress'));
    });
    this.stopSync = onSyncStarted(() => this.markDirty(true));
    if (typeof document !== 'undefined') {
      this.onVisibility = () => {
        if (document.hidden) {
          this.clearTimers();
          return;
        }
        void this.refresh().catch(() => {});
      };
      document.addEventListener('visibilitychange', this.onVisibility);
    }
    void this.refresh().catch(() => {});
  }

  private deactivate(): void {
    this.stopLive?.();
    this.stopLive = null;
    this.stopSync?.();
    this.stopSync = null;
    if (this.onVisibility && typeof document !== 'undefined') {
      document.removeEventListener('visibilitychange', this.onVisibility);
    }
    this.onVisibility = null;
    this.clearTimers();
  }

  private hidden(): boolean {
    return typeof document !== 'undefined' && document.hidden;
  }

  private markDirty(immediate: boolean): void {
    this.dirty = true;
    if (this.retainCount === 0 || this.hidden()) return;
    const delay = immediate ? 0 : Math.max(0, this.lastStartAt + LIVE_COALESCE_MS - Date.now());
    this.scheduleLive(delay);
  }

  private startRequest(): Promise<StatusResponse> {
    if (this.inFlight) return this.inFlight;
    this.clearTimers();
    this.dirty = false;
    this.lastStartAt = Date.now();
    this.loading = true;
    let request!: Promise<StatusResponse>;
    request = api
      .status()
      .then((next) => {
        this.current = next;
        this.lastError = null;
        return next;
      })
      .catch((err) => {
        this.lastError = err;
        throw err;
      })
      .finally(() => {
        this.loading = false;
        if (this.inFlight === request) this.inFlight = null;
        this.afterRequest();
      });
    this.inFlight = request;
    return request;
  }

  private afterRequest(): void {
    if (this.retainCount === 0 || this.hidden()) return;
    this.schedulePoll();
    if (this.dirty) {
      const delay = Math.max(0, this.lastStartAt + LIVE_COALESCE_MS - Date.now());
      this.scheduleLive(delay);
    }
  }

  private schedulePoll(): void {
    this.clearPollTimer();
    if (this.retainCount === 0 || this.hidden() || this.inFlight) return;
    const delay = statusHasActiveWork(this.current) ? ACTIVE_POLL_MS : IDLE_POLL_MS;
    this.pollTimer = setTimeout(() => {
      this.pollTimer = null;
      if (this.retainCount === 0 || this.hidden()) return;
      void this.refresh().catch(() => {});
    }, delay);
  }

  private scheduleLive(delay: number): void {
    if (this.retainCount === 0 || this.hidden()) return;
    const due = Date.now() + delay;
    if (this.liveTimer && this.liveDueAt <= due) return;
    if (this.liveTimer) clearTimeout(this.liveTimer);
    this.liveDueAt = due;
    this.liveTimer = setTimeout(() => {
      this.liveTimer = null;
      this.liveDueAt = 0;
      if (this.retainCount === 0 || this.hidden()) return;
      void this.refresh().catch(() => {});
    }, delay);
  }

  private clearPollTimer(): void {
    if (this.pollTimer) {
      clearTimeout(this.pollTimer);
      this.pollTimer = null;
    }
  }

  private clearLiveTimer(): void {
    if (this.liveTimer) {
      clearTimeout(this.liveTimer);
      this.liveTimer = null;
    }
    this.liveDueAt = 0;
  }

  private clearTimers(): void {
    this.clearPollTimer();
    this.clearLiveTimer();
  }
}

export const statusStore = new StatusStore();
