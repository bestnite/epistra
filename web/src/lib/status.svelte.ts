import { api, type StatusMailbox, type StatusResponse, type StatusSummary } from '$lib/api';
import { isLiveConnected, onLiveConnection, onLiveEvent, type LiveConnection, type LiveEvent } from '$lib/live';
import { onSyncStarted } from '$lib/sync-bus';
import { resources, type ResourceEvent } from '$lib/resources.svelte';

const ACTIVE_POLL_MS = 2000;
const IDLE_POLL_SSE_MS = 60_000;
const IDLE_POLL_OFFLINE_MS = 15_000;
const LIVE_COALESCE_MS = 1000;
const RESUME_COALESCE_MS = 80;
const RESUME_DEDUPE_MS = 500;
const MAIL_COALESCE_MS = 150;

// Fast summary polling is only needed while work is running. Paused and
// failed states are terminal until the user acts again.
function mailboxHasActiveWork(m: StatusMailbox): boolean {
  const state = String(m.state || '');
  if (state === 'paused' || state === 'error' || state === 'needs_reauth') return false;
  if (m.running || m.progress || m.archive?.status === 'enumerating' || m.archive?.status === 'running') return true;
  return m.headerIndex?.status === 'indexing';
}
const mailboxSyncActive = (m: StatusMailbox) => Boolean(m.running || m.progress);

interface ChannelOptions<T> {
  fetch: () => Promise<T>;
  apply: (value: T) => void;
  onError: (error: unknown) => void;
  onStart?: () => void;
  onFinish?: () => void;
  hasActiveWork: () => boolean;
  isEligible: () => boolean;
  idleDelayMs: () => number;
}
type TimerKind = 'poll' | 'hint';

// Single-flight refresh channel with an adaptive poll timer. A genuinely new
// change observed while a request is in flight queues at most one follow-up.
class PollChannel<T> {
  private inFlight: Promise<T> | null = null;
  private followUp: Promise<T> | null = null;
  private timer: ReturnType<typeof setTimeout> | null = null;
  private timerDueAt = 0;
  private timerKind: TimerKind = 'poll';
  private generation = 0;
  private progressPending = false;
  private failed = false;
  private updatedAt = 0;
  constructor(private readonly opts: ChannelOptions<T>) {}

  activate(): void {
    if (!this.opts.isEligible() || this.inFlight || this.followUp) return;
    if (this.timer && this.timerKind === 'hint') return;
    this.clearTimer();
    const age = Date.now() - this.updatedAt;
    const interval = this.opts.hasActiveWork() ? ACTIVE_POLL_MS : this.opts.idleDelayMs();
    if (!this.failed && age < interval) {
      this.schedule(interval - age, 'poll');
      return;
    }
    void this.start().catch(() => {});
  }
  pause(resetProgress = false): void {
    this.clearTimer();
    if (resetProgress) this.progressPending = false;
  }
  refresh(fresh = false): Promise<T> {
    if (this.inFlight) return fresh ? this.ensureFollowUp() : this.inFlight;
    if (this.followUp) return this.followUp;
    this.clearTimer();
    return this.start();
  }
  notifyChange(): void {
    if (!this.opts.isEligible() || this.followUp) return;
    if (this.inFlight) void this.ensureFollowUp();
    else this.schedule(MAIL_COALESCE_MS, 'hint');
  }
  // Progress hints never overlap requests: active polling covers them, and
  // an idle page refreshes once to discover the started work.
  notifyProgress(): void {
    if (!this.opts.isEligible() || this.followUp) return;
    if (this.inFlight) this.progressPending = true;
    else if (!this.opts.hasActiveWork()) this.schedule(LIVE_COALESCE_MS, 'hint');
  }
  reschedulePoll(): void {
    if (!this.timer || this.timerKind !== 'poll' || this.inFlight || this.followUp || !this.opts.isEligible()) return;
    this.clearTimer();
    this.schedulePoll();
  }
  reset(): void {
    this.generation += 1;
    this.updatedAt = 0;
    this.clearTimer();
    this.inFlight = null;
    this.followUp = null;
    this.progressPending = false;
    this.failed = false;
  }

  private start(): Promise<T> {
    if (this.inFlight) return this.inFlight;
    this.clearTimer();
    this.progressPending = false;
    this.failed = false;
    const generation = this.generation;
    this.opts.onStart?.();
    let request!: Promise<T>;
    request = (async () => {
      try {
        const value = await this.opts.fetch();
        if (generation === this.generation) {
          this.updatedAt = Date.now();
          this.opts.apply(value);
        }
        return value;
      } catch (error) {
        if (generation === this.generation) {
          this.failed = true;
          this.opts.onError(error);
        }
        throw error;
      } finally {
        if (generation === this.generation && this.inFlight === request) {
          this.inFlight = null;
          this.opts.onFinish?.();
          this.afterRequest();
        }
      }
    })();
    this.inFlight = request;
    return request;
  }
  private ensureFollowUp(): Promise<T> {
    if (this.followUp) return this.followUp;
    const previous = this.inFlight;
    if (!previous) {
      this.clearTimer();
      return this.start();
    }
    const generation = this.generation;
    let followUp!: Promise<T>;
    followUp = (async () => {
      const settled = await previous.catch(() => null);
      if (generation !== this.generation) throw new Error('Status was reset');
      if (this.followUp === followUp) this.followUp = null;
      if (!this.opts.isEligible()) {
        if (settled !== null) return settled;
        throw new Error('Status polling is inactive');
      }
      return this.start();
    })();
    this.followUp = followUp;
    followUp.catch(() => {});
    return followUp;
  }
  private afterRequest(): void {
    if (!this.opts.isEligible() || this.followUp) return;
    if (this.progressPending) {
      this.progressPending = false;
      if (!this.opts.hasActiveWork()) {
        this.schedule(LIVE_COALESCE_MS, 'hint');
        return;
      }
    }
    this.schedulePoll();
  }
  private schedulePoll(): void {
    if (!this.opts.isEligible()) return;
    let delay = this.opts.hasActiveWork() ? ACTIVE_POLL_MS : this.opts.idleDelayMs();
    if (this.failed) delay = Math.min(delay, IDLE_POLL_OFFLINE_MS);
    this.schedule(delay, 'poll');
  }
  private schedule(delay: number, kind: TimerKind): void {
    if (!this.opts.isEligible()) return;
    const due = Date.now() + Math.max(0, delay);
    if (this.timer) {
      if (this.timerDueAt <= due) return;
      clearTimeout(this.timer);
    }
    this.timerDueAt = due;
    this.timerKind = kind;
    this.timer = setTimeout(() => {
      this.timer = null;
      this.timerDueAt = 0;
      if (!this.opts.isEligible() || this.inFlight || this.followUp) return;
      void this.start().catch(() => {});
    }, Math.max(0, delay));
  }
  private clearTimer(): void {
    if (this.timer) clearTimeout(this.timer);
    this.timer = null;
    this.timerDueAt = 0;
  }
}

interface SummaryResult {
  value: StatusSummary;
  epoch: number;
  draftRevision: number;
}

class StatusStore {
  current = $state<StatusResponse | null>(null);
  loading = $state(false);
  lastError = $state<unknown>(null);
  summary = $state<StatusSummary | null>(null);
  summaryError = $state<unknown>(null);

  private lightRetainers = 0;
  private fullRetainers = 0;
  private listenersOn = false;
  private liveConnected = false;
  private stops: Array<() => void> = [];
  private visibilityHandler: (() => void) | null = null;
  private focusHandler: (() => void) | null = null;
  private resumeTimer: ReturnType<typeof setTimeout> | null = null;
  private lastResumeAt = 0;
  private mailTimer: ReturnType<typeof setTimeout> | null = null;
  private mailFallbackTimer: ReturnType<typeof setTimeout> | null = null;
  private mailIds = new Set<string>();
  private mailAll = false;
  private hiddenHint = false;
  private sseFinished = new Set<string>();

  private readonly summaryChannel = new PollChannel<SummaryResult>({
    fetch: async () => {
      const epoch = resources.epoch;
      const draftRevision = resources.draftRevision;
      return { value: await api.statusSummary(), epoch, draftRevision };
    },
    apply: (result) => this.applySummary(result),
    onError: (error) => { this.summaryError = error; },
    hasActiveWork: () => !this.summary?.workersPaused && (this.summary?.mailboxes || []).some(mailboxHasActiveWork),
    isEligible: () => this.lightRetainers > 0 && !this.hidden(),
    idleDelayMs: () => (this.liveConnected ? IDLE_POLL_SSE_MS : IDLE_POLL_OFFLINE_MS)
  });

  // Full status refreshes on terminal changes and the idle cadence, never at
  // the fast progress cadence. Progress comes from the summary channel.
  private readonly fullChannel = new PollChannel<StatusResponse>({
    fetch: () => api.status(),
    apply: (next) => this.applyFull(next),
    onError: (error) => { this.lastError = error; },
    onStart: () => { this.loading = true; },
    onFinish: () => { this.loading = false; },
    hasActiveWork: () => false,
    isEligible: () => this.fullRetainers > 0 && !this.hidden(),
    idleDelayMs: () => (this.liveConnected ? IDLE_POLL_SSE_MS : IDLE_POLL_OFFLINE_MS)
  });

  // Default retain is the lightweight summary. Pages that render statistics
  // pass { full: true } to keep complete status fresh at a low cadence.
  retain(opts: { full?: boolean } = {}): () => void {
    const full = Boolean(opts.full);
    if (full) this.fullRetainers += 1;
    else this.lightRetainers += 1;
    this.startListeners();
    if (full && this.fullRetainers === 1) this.fullChannel.activate();
    if (!full && this.lightRetainers === 1) this.summaryChannel.activate();
    let released = false;
    return () => {
      if (released) return;
      released = true;
      if (full) {
        this.fullRetainers = Math.max(0, this.fullRetainers - 1);
        if (this.fullRetainers === 0) this.fullChannel.pause(true);
      } else {
        this.lightRetainers = Math.max(0, this.lightRetainers - 1);
        if (this.lightRetainers === 0) this.summaryChannel.pause(true);
      }
      if (this.lightRetainers === 0 && this.fullRetainers === 0) this.stopListeners();
    };
  }
  refresh(opts: { fresh?: boolean } = {}): Promise<StatusResponse> {
    return this.fullChannel.refresh(Boolean(opts.fresh));
  }
  async refreshSummary(fresh = false): Promise<StatusSummary> {
    return (await this.summaryChannel.refresh(fresh)).value;
  }

  // A completion hint can precede the HTTP response even on a fast network.
  flushSyncHints() {
    this.flushMailInvalidation();
  }

  private applySummary(result: SummaryResult): void {
    const previous = this.summary;
    this.summary = result.value;
    this.summaryError = null;
    // Only apply the draft count when no resource mutation happened while the
    // request was in flight; a newer count or reset owns the value then.
    if (resources.epoch === result.epoch && resources.draftRevision === result.draftRevision) {
      resources.setDraftCount(result.value.editableDraftCount ?? 0);
    }
    this.calibrateMailboxes(previous?.mailboxes || null, result.value.mailboxes || []);
  }
  private applyFull(next: StatusResponse): void {
    const previous = this.current;
    this.current = next;
    this.lastError = null;
    if (this.lightRetainers === 0) this.calibrateMailboxes(previous?.mailboxes || null, next.mailboxes || []);
  }
  // Completion calibration catches missed SSE hints: when a mailbox stops
  // syncing or records a successful run, invalidate its cached list.
  private calibrateMailboxes(previous: StatusMailbox[] | null, next: StatusMailbox[]): void {
    if (previous) {
      const beforeById = new Map(previous.map((m) => [m.id, m]));
      for (const mailbox of next) {
        const before = beforeById.get(mailbox.id);
        if (!before) continue;
        const finished = mailboxSyncActive(before) && !mailboxSyncActive(mailbox);
        if (!finished && before.lastSuccessAt === mailbox.lastSuccessAt) continue;
        if (this.sseFinished.has(mailbox.id)) {
          if (!mailboxSyncActive(mailbox)) this.sseFinished.delete(mailbox.id);
          continue;
        }
        this.queueMailInvalidation(mailbox.id);
      }
    }
    for (const id of Array.from(this.sseFinished)) {
      const mailbox = next.find((m) => m.id === id);
      if (!mailbox || !mailboxSyncActive(mailbox)) this.sseFinished.delete(id);
    }
  }
  // Coalesce list invalidations for a short window so simultaneous sync
  // completions or pushes cause one list refresh, not one per event.
  private queueMailInvalidation(mailboxId?: string): void {
    if (mailboxId) this.mailIds.add(mailboxId);
    else this.mailAll = true;
    if (this.hidden() || this.mailTimer) return;
    this.mailTimer = setTimeout(() => {
      this.mailTimer = null;
      this.flushMailInvalidation();
    }, MAIL_COALESCE_MS);
  }
  private flushMailInvalidation(): void {
    if (this.mailTimer) clearTimeout(this.mailTimer);
    this.mailTimer = null;
    if (this.hidden() || (!this.mailAll && this.mailIds.size === 0)) return;
    if (!this.mailAll && this.mailIds.size === 1) {
      const [mailboxId] = this.mailIds;
      this.mailIds.clear();
      resources.invalidate({ kind: 'mail', mailboxId });
      return;
    }
    this.mailAll = false;
    this.mailIds.clear();
    resources.invalidate({ kind: 'mail' });
  }
  // Independent low-frequency list fallback that keeps running even while a
  // long sync keeps the summary on the fast cadence.
  private scheduleMailFallback(): void {
    if (this.mailFallbackTimer) clearTimeout(this.mailFallbackTimer);
    this.mailFallbackTimer = null;
    if (!this.listenersOn || this.hidden()) return;
    this.mailFallbackTimer = setTimeout(() => {
      this.mailFallbackTimer = null;
      if (!this.listenersOn || this.hidden()) return;
      this.queueMailInvalidation();
      this.scheduleMailFallback();
    }, this.liveConnected ? IDLE_POLL_SSE_MS : IDLE_POLL_OFFLINE_MS);
  }

  private startListeners(): void {
    if (this.listenersOn) return;
    this.listenersOn = true;
    this.liveConnected = isLiveConnected();
    this.stops.push(onLiveEvent((event) => this.handleLiveEvent(event)));
    this.stops.push(onLiveConnection((state) => this.handleLiveConnection(state)));
    this.stops.push(onSyncStarted(() => this.handleSyncStarted()));
    this.stops.push(resources.subscribe((event) => this.handleResourceEvent(event)));
    if (typeof document !== 'undefined') {
      this.visibilityHandler = () => (document.hidden ? this.handleHidden() : this.queueResume());
      document.addEventListener('visibilitychange', this.visibilityHandler);
    }
    if (typeof window !== 'undefined') {
      this.focusHandler = () => {
        if (typeof document === 'undefined' || !document.hidden) this.queueResume();
      };
      window.addEventListener('focus', this.focusHandler);
    }
    this.scheduleMailFallback();
  }
  private stopListeners(): void {
    if (!this.listenersOn) return;
    this.listenersOn = false;
    for (const stop of this.stops.splice(0)) {
      try { stop(); } catch { /* Listener teardown must not block cleanup. */ }
    }
    if (this.visibilityHandler && typeof document !== 'undefined') {
      document.removeEventListener('visibilitychange', this.visibilityHandler);
    }
    if (this.focusHandler && typeof window !== 'undefined') window.removeEventListener('focus', this.focusHandler);
    this.visibilityHandler = null;
    this.focusHandler = null;
    this.lastResumeAt = 0;
    for (const timer of [this.resumeTimer, this.mailTimer, this.mailFallbackTimer]) {
      if (timer) clearTimeout(timer);
    }
    this.resumeTimer = null;
    this.mailTimer = null;
    this.mailFallbackTimer = null;
    this.mailIds.clear();
    this.mailAll = false;
    this.sseFinished.clear();
    this.summaryChannel.pause(true);
    this.fullChannel.pause(true);
  }
  private hidden(): boolean {
    return typeof document !== 'undefined' && document.hidden;
  }

  private queueResume(): void {
    if (!this.listenersOn || this.resumeTimer) return;
    // Focus and visibilitychange usually fire together; merge them.
    this.resumeTimer = setTimeout(() => {
      this.resumeTimer = null;
      this.resumeNow();
    }, RESUME_COALESCE_MS);
  }
  private resumeNow(): void {
    if (!this.listenersOn || this.hidden()) return;
    this.flushMailInvalidation();
    if (!this.mailFallbackTimer) this.scheduleMailFallback();
    const now = Date.now();
    if (now - this.lastResumeAt < RESUME_DEDUPE_MS && !this.hiddenHint) return;
    this.lastResumeAt = now;
    resources.invalidate({ kind: 'resume' });
    if (this.hiddenHint) {
      this.hiddenHint = false;
      this.summaryChannel.notifyChange();
      this.fullChannel.notifyChange();
    } else {
      this.summaryChannel.activate();
      this.fullChannel.activate();
    }
  }
  private handleHidden(): void {
    if (this.mailTimer) this.hiddenHint = true;
    this.lastResumeAt = 0;
    if (this.resumeTimer) clearTimeout(this.resumeTimer);
    if (this.mailTimer) clearTimeout(this.mailTimer);
    if (this.mailFallbackTimer) clearTimeout(this.mailFallbackTimer);
    this.resumeTimer = null;
    this.mailTimer = null;
    this.mailFallbackTimer = null;
    this.summaryChannel.pause();
    this.fullChannel.pause();
  }
  private handleLiveEvent(event: LiveEvent): void {
    if (event.kind !== 'mailbox-changed') return;
    if (this.hidden()) this.hiddenHint = true;
    const reason = typeof event.reason === 'string' ? event.reason : '';
    if (reason.endsWith('-progress')) {
      if (!this.hidden()) this.summaryChannel.notifyProgress();
      return;
    }
    const mailboxId = typeof event.mailboxId === 'string' && event.mailboxId ? event.mailboxId : undefined;
    if (reason === 'mutation-failed') {
      this.queueMailInvalidation(mailboxId);
      if (this.hidden()) return;
      this.summaryChannel.notifyChange();
      this.fullChannel.notifyChange();
      return;
    }
    if (reason === 'push' || reason === 'sync-finished') {
      if (reason === 'sync-finished' && mailboxId) this.sseFinished.add(mailboxId);
      this.queueMailInvalidation(mailboxId);
    }
    if (reason === 'messages-changed') {
      resources.invalidate({ kind: 'messages', mailboxId });
    }
    if (this.hidden()) return;
    this.summaryChannel.notifyChange();
    if (reason !== 'push') this.fullChannel.notifyChange();
  }
  private handleLiveConnection(state: LiveConnection): void {
    if (state.connected === this.liveConnected && !state.reconnected) return;
    this.liveConnected = state.connected;
    if (state.reconnected) {
      if (this.hidden()) this.hiddenHint = true;
      this.queueMailInvalidation();
      if (!this.hidden()) {
        this.summaryChannel.notifyChange();
        this.fullChannel.notifyChange();
      }
    } else {
      this.summaryChannel.reschedulePoll();
      this.fullChannel.reschedulePoll();
    }
    this.scheduleMailFallback();
  }
  private handleSyncStarted(): void {
    if (this.hidden()) this.hiddenHint = true;
    else if (!this.sseFinished.size) this.summaryChannel.notifyChange();
  }
  private handleResourceEvent(event: ResourceEvent): void {
    if (event.kind === 'reset') this.resetSession();
    if (event.kind === 'mailboxes' || event.op === 'remove') {
      if (this.hidden()) this.hiddenHint = true;
      else this.summaryChannel.notifyChange();
    }
  }
  private resetSession(): void {
    this.hiddenHint = false;
    this.summary = null;
    this.summaryError = null;
    this.current = null;
    this.lastError = null;
    this.loading = false;
    this.sseFinished.clear();
    if (this.mailTimer) clearTimeout(this.mailTimer);
    this.mailTimer = null;
    this.mailIds.clear();
    this.mailAll = false;
    this.summaryChannel.reset();
    this.fullChannel.reset();
    // A session swap can keep mounted consumers. Let the view unmount first
    // when this is a logout, then reload for a still-active session.
    setTimeout(() => {
      if (!this.listenersOn || this.hidden()) return;
      this.summaryChannel.activate();
      this.fullChannel.activate();
      this.scheduleMailFallback();
    }, 0);
  }
}

export const statusStore = new StatusStore();
