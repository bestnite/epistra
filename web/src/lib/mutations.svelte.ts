import type { MutationEnqueueResult, MutationJob, MutationOp } from '$lib/api';
import { api } from '$lib/api';
import { onLiveConnection, onLiveEvent, type LiveEvent } from '$lib/live';
import { resources } from '$lib/resources.svelte';
import { app } from '$lib/state.svelte';
import { t } from '$lib/i18n/index.svelte';

const ACTIVE_POLL_MS = 1500;
const ACTIVE_STATES = new Set(['pending', 'running', 'retry']);
const SYNC_COALESCE_MS = 60;

export interface MutationFailure {
  jobId: string;
  mailboxId?: string;
  messageId?: string;
  op?: string;
  error?: string;
  unsupported?: boolean;
  unknown?: boolean;
}

export type MutationTerminalOutcome = 'succeeded' | 'failed' | 'unknown' | 'superseded';

export function mutationErrorReason(error?: string, unsupported?: boolean): string {
  if (!error && !unsupported) return t('error.generic');
  if (unsupported) return t('error.unsupported');
  const raw = (error || '').trim();
  if (!raw) return t('error.generic');
  const lower = raw.toLowerCase();
  if (lower.includes('unsupported') || lower.includes('not supported')) return t('error.unsupported');
  if (lower.includes('not_found') || lower.includes('not found')) return t('error.notFound');
  if (lower.includes('forbidden') || lower.includes('permission')) return t('error.forbidden');
  if (lower.includes('conflict')) return t('error.conflict');
  if (lower.includes('rate limit') || lower.includes('too many')) return t('error.rateLimited');
  if (lower.includes('timeout')) return t('error.timeout');
  if (lower.includes('reauth')) return t('error.reauthRequired');
  return raw;
}

function isActiveState(state: string | undefined): boolean {
  return Boolean(state && ACTIVE_STATES.has(state));
}

function terminalOutcome(state: string | undefined): MutationTerminalOutcome | null {
  switch (state) {
    case 'succeeded':
      return 'succeeded';
    case 'failed':
      return 'failed';
    case 'unknown':
      return 'unknown';
    case 'superseded':
      return 'superseded';
    default:
      return null;
  }
}

interface TrackedJob {
  job: MutationJob;
  at: number;
}

interface TrackInfo {
  mailboxId?: string;
  messageId?: string;
  op: MutationOp | string;
  folderId?: string;
  requestId?: string;
}

class MutationQueueStore {
  jobs = $state.raw<MutationJob[]>([]);
  synced = $state(false);

  private retainers = 0;
  private stops: Array<() => void> = [];
  private visibilityHandler: (() => void) | null = null;
  private focusHandler: (() => void) | null = null;
  private syncTimer: ReturnType<typeof setTimeout> | null = null;
  private syncDueAt = 0;
  private pollTimer: ReturnType<typeof setTimeout> | null = null;
  private broadcastTimer: ReturnType<typeof setTimeout> | null = null;
  private broadcastMailboxes = new Set<string>();
  private broadcastAll = false;
  private syncing: Promise<void> | null = null;
  private syncAgain = false;
  private localJobs = new Map<string, TrackedJob>();
  private failedIds = new Set<string>();
  private failureHandlers = new Set<(failure: MutationFailure) => void>();
  private terminalHandlers = new Set<(job: MutationJob, outcome: MutationTerminalOutcome) => void>();

  retain(): () => void {
    this.retainers += 1;
    this.start();
    let released = false;
    return () => {
      if (released) return;
      released = true;
      this.retainers = Math.max(0, this.retainers - 1);
      if (this.retainers === 0) this.stop();
    };
  }

  activeForMessage(messageId: string): MutationJob[] {
    return this.jobs.filter((job) => job.messageId === messageId);
  }

  hasPendingForMessage(messageId: string): boolean {
    return this.jobs.some((job) => job.messageId === messageId);
  }

  hasPendingReadState(messageId: string): boolean {
    return this.jobs.some((job) => job.messageId === messageId && (job.op === 'read' || job.op === 'unread'));
  }

  onFailed(handler: (failure: MutationFailure) => void): () => void {
    this.failureHandlers.add(handler);
    return () => { this.failureHandlers.delete(handler); };
  }

  onTerminal(handler: (job: MutationJob, outcome: MutationTerminalOutcome) => void): () => void {
    this.terminalHandlers.add(handler);
    return () => { this.terminalHandlers.delete(handler); };
  }

  trackEnqueued(result: MutationEnqueueResult, info: TrackInfo): void {
    if (result.status !== 'queued' || !result.jobId) {
      this.scheduleSync();
      return;
    }
    const jobId = result.jobId;
    if (this.failedIds.has(jobId)) return;
    if (!this.jobs.some((job) => job.id === jobId)) {
      const now = new Date().toISOString();
      const job: MutationJob = {
        id: jobId,
        requestId: info.requestId || '',
        mailboxId: info.mailboxId || '',
        messageId: info.messageId || result.id,
        providerId: '',
        op: info.op,
        folderId: info.folderId,
        state: 'pending',
        attempts: 0,
        createdAt: now,
        updatedAt: now
      };
      this.jobs = [...this.jobs, job];
      this.localJobs.set(jobId, { job, at: Date.now() });
    }
    this.ensurePoll();
    this.scheduleBroadcast(info.mailboxId);
    this.scheduleSync();
  }

  private start(): void {
    if (this.stops.length) return;
    this.stops.push(onLiveEvent((event) => this.handleLiveEvent(event)));
    this.stops.push(onLiveConnection((state) => {
      if (state.reconnected) this.scheduleSync(0);
    }));
    this.stops.push(resources.subscribe((event) => {
      if (event.kind === 'reset') {
        this.reset();
        return;
      }
      if (event.kind === 'mutations' || event.kind === 'mail' || event.kind === 'messages' || event.kind === 'resume') {
        this.scheduleSync();
      }
    }));
    if (typeof document !== 'undefined') {
      this.visibilityHandler = () => {
        if (!document.hidden) this.scheduleSync(0);
      };
      document.addEventListener('visibilitychange', this.visibilityHandler);
    }
    if (typeof window !== 'undefined') {
      this.focusHandler = () => this.scheduleSync();
      window.addEventListener('focus', this.focusHandler);
    }
    void this.sync();
    this.ensurePoll();
  }

  private stop(): void {
    for (const stop of this.stops.splice(0)) {
      try { stop(); } catch { /* Listener teardown must not block cleanup. */ }
    }
    if (this.visibilityHandler && typeof document !== 'undefined') {
      document.removeEventListener('visibilitychange', this.visibilityHandler);
    }
    if (this.focusHandler && typeof window !== 'undefined') {
      window.removeEventListener('focus', this.focusHandler);
    }
    this.visibilityHandler = null;
    this.focusHandler = null;
    for (const timer of [this.syncTimer, this.pollTimer, this.broadcastTimer]) {
      if (timer) clearTimeout(timer);
    }
    this.syncTimer = null;
    this.pollTimer = null;
    this.broadcastTimer = null;
    this.syncDueAt = 0;
    this.broadcastMailboxes.clear();
    this.broadcastAll = false;
  }

  private reset(): void {
    this.jobs = [];
    this.synced = false;
    this.localJobs.clear();
    this.failedIds.clear();
    this.syncing = null;
    this.syncAgain = false;
    this.pollTimer && clearTimeout(this.pollTimer);
    this.pollTimer = null;
    this.syncTimer && clearTimeout(this.syncTimer);
    this.syncTimer = null;
    this.syncDueAt = 0;
    this.scheduleSync(0);
  }

  private scheduleSync(delay = SYNC_COALESCE_MS): void {
    if (!this.retainers) return;
    const due = Date.now() + Math.max(0, delay);
    if (this.syncTimer && (this.syncDueAt <= due || this.syncing)) return;
    if (this.syncTimer) clearTimeout(this.syncTimer);
    this.syncDueAt = due;
    this.syncTimer = setTimeout(() => {
      this.syncTimer = null;
      this.syncDueAt = 0;
      void this.sync();
    }, Math.max(0, delay));
  }

  private sync(): Promise<void> {
    if (!this.retainers) return Promise.resolve();
    if (this.syncing) {
      this.syncAgain = true;
      return this.syncing;
    }
    let task!: Promise<void>;
    task = (async () => {
      try {
        await this.syncPending();
      } catch {
        // The next poll, reconnect, or visibility event retries.
      } finally {
        if (this.syncing === task) {
          this.syncing = null;
          if (!this.synced) this.synced = true;
        }
        this.ensurePoll();
        if (this.syncAgain && this.retainers) {
          this.syncAgain = false;
          this.scheduleSync(0);
        }
      }
    })();
    this.syncing = task;
    return task;
  }

  private async syncPending(): Promise<void> {
    const now = Date.now();
    const pendingRes = await api.mutations.list({ includeTerminal: false, limit: 200 });
    const serverPending: MutationJob[] = [];
    const serverIds = new Set<string>();
    for (const job of pendingRes.jobs || []) {
      if (!job?.id || !isActiveState(job.state) || this.failedIds.has(job.id)) continue;
      serverPending.push(job);
      serverIds.add(job.id);
      this.localJobs.delete(job.id);
    }
    const active = [...serverPending];
    const activeIds = new Set(serverIds);
    for (const [id, tracked] of Array.from(this.localJobs)) {
      if (serverIds.has(id)) {
        this.localJobs.delete(id);
        continue;
      }
      if (this.failedIds.has(id)) {
        this.localJobs.delete(id);
        continue;
      }
      if (now - tracked.at < 5000) {
        active.push(tracked.job);
        activeIds.add(id);
      } else {
        this.localJobs.delete(id);
      }
    }

    const previous = new Map(this.jobs.map((job) => [job.id, job]));
    const resolveIds = new Set<string>();
    for (const id of previous.keys()) {
      if (!serverIds.has(id)) resolveIds.add(id);
    }
    for (const [id, tracked] of this.localJobs) {
      if (!serverIds.has(id) && now - tracked.at >= 5000) resolveIds.add(id);
    }

    const terminals = new Map<string, MutationJob>();
    let resolveFailed = false;
    if (resolveIds.size) {
      try {
        const recent = await api.mutations.list({ includeTerminal: true, limit: 500 });
        for (const job of recent.jobs || []) {
          if (!job?.id || !resolveIds.has(job.id)) continue;
          if (!isActiveState(job.state)) terminals.set(job.id, job);
        }
      } catch {
        resolveFailed = true;
      }
    }

    const finalActive = active.filter((job) => {
      if (!job?.id) return false;
      if (this.failedIds.has(job.id)) return false;
      if (terminals.has(job.id)) {
        this.localJobs.delete(job.id);
        return false;
      }
      if (serverIds.has(job.id)) return true;
      if (this.localJobs.has(job.id)) return true;
      if (resolveFailed && previous.has(job.id)) return true;
      return false;
    });
    if (resolveFailed) {
      for (const [id, prevJob] of previous) {
        if (!activeIds.has(id) && !finalActive.some((job) => job.id === id) && !this.failedIds.has(id)) {
          finalActive.push(prevJob);
        }
      }
    }
    const finalIds = new Set(finalActive.map((job) => job.id));
    this.jobs = finalActive;
    if (!this.synced) this.synced = true;

    const refreshMailboxes = new Set<string>();
    let refreshAll = false;
    const markRefresh = (mailboxId?: string) => {
      if (mailboxId) refreshMailboxes.add(mailboxId);
      else refreshAll = true;
    };

    for (const [id, prevJob] of previous) {
      if (finalIds.has(id)) continue;
      if (this.failedIds.has(id)) continue;
      if (resolveFailed && resolveIds.has(id)) continue;
      const terminal = terminals.get(id);
      if (terminal) {
        const outcome = terminalOutcome(terminal.state);
        if (outcome === 'failed' || outcome === 'unknown') {
          this.failJob({
            jobId: terminal.id,
            mailboxId: terminal.mailboxId || prevJob.mailboxId,
            messageId: terminal.messageId || prevJob.messageId,
            op: terminal.op || prevJob.op,
            error: terminal.error,
            unsupported: terminal.unsupported,
            unknown: outcome === 'unknown'
          }, 'poll');
        } else {
          this.emitTerminal(terminal, outcome || 'succeeded');
          markRefresh(terminal.mailboxId || prevJob.mailboxId);
        }
      } else {
        markRefresh(prevJob.mailboxId);
      }
    }

    if (refreshAll) resources.invalidate({ kind: 'mail' });
    else for (const mailboxId of refreshMailboxes) resources.invalidate({ kind: 'mail', mailboxId });
  }

  private ensurePoll(): void {
    if (!this.retainers) return;
    if (!this.jobs.length) {
      if (this.pollTimer) clearTimeout(this.pollTimer);
      this.pollTimer = null;
      return;
    }
    if (this.pollTimer) return;
    this.pollTimer = setTimeout(() => {
      this.pollTimer = null;
      void this.sync();
    }, ACTIVE_POLL_MS);
  }

  private scheduleBroadcast(mailboxId?: string): void {
    if (!this.retainers) return;
    if (mailboxId) this.broadcastMailboxes.add(mailboxId);
    else this.broadcastAll = true;
    if (this.broadcastTimer) return;
    this.broadcastTimer = setTimeout(() => {
      this.broadcastTimer = null;
      const all = this.broadcastAll;
      const mailboxes = [...this.broadcastMailboxes];
      this.broadcastAll = false;
      this.broadcastMailboxes.clear();
      if (all || mailboxes.length !== 1) resources.invalidate({ kind: 'mutations' });
      else resources.invalidate({ kind: 'mutations', mailboxId: mailboxes[0] });
    }, 30);
  }

  private removeJob(id: string): void {
    if (!this.jobs.some((job) => job.id === id)) return;
    this.jobs = this.jobs.filter((job) => job.id !== id);
    this.localJobs.delete(id);
  }

  private failJob(failure: MutationFailure, source: 'sse' | 'poll'): void {
    if (failure.jobId && this.failedIds.has(failure.jobId)) {
      this.removeJob(failure.jobId);
      return;
    }
    if (failure.jobId) {
      this.failedIds.add(failure.jobId);
      if (this.failedIds.size > 500) {
        const first = this.failedIds.values().next().value;
        if (first) this.failedIds.delete(first);
      }
      this.removeJob(failure.jobId);
    }
    for (const handler of Array.from(this.failureHandlers)) {
      try { handler(failure); } catch { /* A view error must not block other listeners. */ }
    }
    if (!failure.jobId || !this.failedIds.has(failure.jobId)) return;
    app.toast({
      title: t('actions.mutationFailed', {
        reason: mutationErrorReason(failure.error, failure.unsupported)
      }),
      variant: 'destructive'
    });
    if (source === 'poll') {
      if (failure.mailboxId) resources.invalidate({ kind: 'mail', mailboxId: failure.mailboxId });
      else resources.invalidate({ kind: 'mail' });
    }
    this.scheduleBroadcast(failure.mailboxId);
    this.scheduleSync();
  }

  private emitTerminal(job: MutationJob, outcome: MutationTerminalOutcome): void {
    for (const handler of Array.from(this.terminalHandlers)) {
      try { handler(job, outcome); } catch { /* One failing view must not stop others. */ }
    }
  }

  private handleLiveEvent(event: LiveEvent): void {
    if (event.kind !== 'mailbox-changed') return;
    const reason = typeof event.reason === 'string' ? event.reason : '';
    if (reason === 'messages-changed') {
      this.scheduleSync();
      return;
    }
    if (reason !== 'mutation-failed') return;
    const str = (value: unknown) => typeof value === 'string' ? value : undefined;
    const jobId = str(event.jobId) || '';
    this.failJob({
      jobId,
      mailboxId: str(event.mailboxId),
      messageId: str(event.messageId),
      op: str(event.op),
      error: str(event.error),
      unsupported: Boolean(event.unsupported),
      unknown: Boolean(event.unknown)
    }, 'sse');
  }
}

export const mutationQueue = new MutationQueueStore();
