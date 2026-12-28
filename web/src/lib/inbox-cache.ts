import type { MessagePage, MessageRow, MutationJob } from './api/types';
import type { ResourceEvent } from './api/runtime';
import type { api } from './api/endpoints';

export const INBOX_FRESH_MS = 30_000;
const MAX_PAGE = 500;
const FLAGS = new Set(['read', 'unread', 'flag', 'unflag']);
const REMOVE = new Set(['archive', 'trash', 'move', 'junk', 'not_junk']);

export interface InboxContext {
  mailboxId: string;
  folderId: string;
  folderRole: string;
  filter: 'all' | 'unread' | 'flagged';
  mailboxName?: string;
  mailboxEmail?: string;
}

type List = typeof api.messages.list;
interface Options {
  list: List;
  subscribe?: (handler: (event: ResourceEvent) => void) => () => void;
  now?: () => number;
  maxContexts?: number;
  maxRows?: number;
  calibrationDelayMs?: number;
  readScroll?: (key: string) => number;
  writeScroll?: (key: string, top: number) => void;
}

interface Mutation {
  op: string;
  ids: Set<string>;
}

function empty(key: string) {
  return {
    key, rows: [] as MessageRow[], nextCursor: null as MessagePage['nextCursor'] | null,
    exhausted: false, providerErrors: [] as NonNullable<MessagePage['providerErrors']>,
    loaded: false, loading: false, refreshing: false, loadingMore: false,
    error: null as unknown, moreError: null as unknown, loadedAt: 0, scrollTop: 0,
    stalled: false, dirty: false, pendingOptimistic: 0
  };
}
export type InboxSnapshot = ReturnType<typeof empty>;
interface Entry {
  ctx: InboxContext;
  data: InboxSnapshot;
  limit?: number;
  revision: number;
  refresh?: Promise<InboxSnapshot>;
  refreshForce: boolean;
  more?: Promise<InboxSnapshot>;
  pending: Set<Mutation>;
  reads: Set<Mutation[]>;
}

export function inboxContextKey({ mailboxId, folderId, folderRole, filter }: InboxContext) {
  return JSON.stringify([mailboxId, folderId, folderId ? '' : folderRole, filter]);
}

function threadKey(row: MessageRow) {
  return `${row.mailboxId}\u0000${row.threadKey || row.id}`;
}

function update(rows: MessageRow[], filter: string, { ids, op }: Mutation) {
  if (REMOVE.has(op)) return rows.filter((row) => !ids.has(row.id));
  if (!FLAGS.has(op)) return rows;
  const next: MessageRow[] = [];
  for (const row of rows) {
    if (!ids.has(row.id)) next.push(row);
    else if (op === 'read' || op === 'unread') {
      if (filter !== 'unread' || op === 'unread') next.push({ ...row, unread: op === 'unread' });
    } else if (filter !== 'flagged' || op === 'flag') next.push({ ...row, flagged: op === 'flag' });
  }
  return next;
}

export function applyMutationToRows(rows: MessageRow[], filter: string, op: string, ids: Iterable<string>) {
  return update(rows, filter, { op, ids: new Set(ids) });
}

// The server orders threads by their newest member, not the date of each
// individual message. Only retain whole threads beyond the refreshed window.
function olderThreads(rows: MessageRow[], fresh: MessageRow[], cursor: NonNullable<MessagePage['nextCursor']>) {
  const replaced = new Set(fresh.map(threadKey));
  const boundary = Date.parse(cursor.beforeTime);
  for (const row of rows) {
    const at = Date.parse(row.receivedAt);
    if (at > boundary || (at === boundary && row.id >= cursor.beforeId)) replaced.add(threadKey(row));
  }
  return rows.filter((row) => !replaced.has(threadKey(row)));
}

// One entry owns its requests, including while another folder is on screen.
// Removing the entry fences both late responses and optimistic write callbacks.
export class InboxCache {
  private readonly options: Options;
  private readonly entries = new Map<string, Entry>();
  private readonly listeners = new Set<(key: string, reason: string) => void>();
  private readonly stop?: () => void;
  private readonly now: () => number;
  private activeKey = '';
  private defaultLimit?: number;
  private pendingJobs: readonly MutationJob[] = [];
  private calibration?: ReturnType<typeof setTimeout>;

  constructor(options: Options) {
    this.options = options;
    this.now = options.now ?? Date.now;
    this.stop = options.subscribe?.((event) => this.handleEvent(event));
  }

  dispose() {
    this.stop?.();
    this.deactivate();
    this.listeners.clear();
  }

  subscribe(listener: (key: string, reason: string) => void) {
    this.listeners.add(listener);
    return () => { this.listeners.delete(listener); };
  }

  private notify(key: string, reason: string) {
    for (const listener of this.listeners) listener(key, reason);
  }

  get activeContextKey() { return this.activeKey; }
  get activeRevision() { return this.entries.get(this.activeKey)?.revision; }

  setLimit(limit: number) {
    this.defaultLimit = limit;
    for (const entry of this.entries.values()) entry.limit = limit;
  }

  setScroll(key: string, top: number) {
    const entry = this.entries.get(key);
    if (!entry) return;
    entry.data.scrollTop = Math.max(0, top);
    this.options.writeScroll?.(key, entry.data.scrollTop);
  }

  getScroll(key: string) {
    return this.entries.get(key)?.data.scrollTop ?? this.options.readScroll?.(key) ?? 0;
  }

  // Pending jobs from the durable queue are an overlay only: the confirmed
  // rows underneath stay intact so a failure can simply reveal them again.
  setPendingJobs(jobs: readonly MutationJob[]) {
    this.pendingJobs = jobs;
    for (const key of this.entries.keys()) this.notify(key, 'pending');
  }

  activate(ctx: InboxContext, limit?: number) {
    const key = inboxContextKey(ctx);
    this.activeKey = key;
    const entry: Entry = this.entries.get(key) ?? {
      ctx, data: { ...empty(key), loading: true, scrollTop: this.getScroll(key) },
      revision: 0, refreshForce: false, pending: new Set(), reads: new Set()
    };
    entry.ctx = ctx;
    entry.limit = limit ?? this.defaultLimit;
    this.entries.delete(key);
    this.entries.set(key, entry);
    this.prune();
    return this.view(entry);
  }

  deactivate() {
    this.activeKey = '';
    clearTimeout(this.calibration);
    this.calibration = undefined;
  }

  snapshot(key: string) {
    const entry = this.entries.get(key);
    return entry ? this.view(entry) : null;
  }

  activeSnapshot() { return this.snapshot(this.activeKey); }

  // Optimistic flags are overlays, never backups of entire rows. A rollback
  // cannot restore a deleted message or overwrite a concurrent server refresh.
  private view(entry: Entry) {
    const snapshot = { ...entry.data };
    // Queue jobs are ordered oldest first so later operations on the same
    // message win. Local optimistic handles apply after them and represent the
    // newest click that has not been accepted by the server yet.
    for (const job of this.pendingJobs) {
      if (!job?.messageId || !job.op) continue;
      if (job.state && !['pending', 'running', 'retry'].includes(job.state)) continue;
      if (entry.ctx.mailboxId && job.mailboxId && job.mailboxId !== entry.ctx.mailboxId) continue;
      if (!FLAGS.has(job.op) && !REMOVE.has(job.op)) continue;
      snapshot.rows = update(snapshot.rows, entry.ctx.filter, { op: job.op, ids: new Set([job.messageId]) });
      snapshot.pendingOptimistic += 1;
    }
    for (const mutation of entry.pending) {
      snapshot.rows = update(snapshot.rows, entry.ctx.filter, mutation);
      snapshot.pendingOptimistic += mutation.ids.size;
    }
    return snapshot;
  }

  private query(entry: Entry): Parameters<List>[0] {
    const { mailboxId, folderId, folderRole, filter } = entry.ctx;
    const query: Parameters<List>[0] = { threaded: true };
    if (mailboxId) query.mailboxId = mailboxId;
    if (folderId) query.folderId = folderId;
    else query.folderRole = folderRole;
    if (filter !== 'all') query.filter = filter;
    if (entry.limit) query.limit = entry.limit;
    return query;
  }

  revalidateActive({ force = false } = {}): Promise<InboxSnapshot> {
    const entry = this.entries.get(this.activeKey);
    if (!entry) return Promise.resolve(empty(''));
    const data = entry.data;
    if (entry.refresh) {
      // A forced call must not be absorbed by an in-flight read; the running
      // loop schedules one more round once the current one settles.
      if (force) entry.refreshForce = true;
      return entry.refresh;
    }
    if (!force && data.loaded && !data.dirty && this.now() - data.loadedAt < INBOX_FRESH_MS) {
      return Promise.resolve(this.view(entry));
    }
    let request: Promise<InboxSnapshot> | undefined;
    request = (async () => {
      let snapshot: InboxSnapshot = this.view(entry);
      try {
        for (;;) {
          entry.refreshForce = false;
          const revision = entry.revision;
          snapshot = await this.read(entry, false);
          const active = this.entries.get(this.activeKey) === entry;
          // Keep revalidating the visible list until a round covers every
          // hint it saw: a forced request that arrived while it was in flight,
          // or a revision bumped by an event during a successful read.
          if (!active || (!entry.refreshForce && (data.error || revision === entry.revision))) break;
        }
      } finally {
        entry.refreshForce = false;
        if (entry.refresh === request) entry.refresh = undefined;
      }
      return snapshot;
    })();
    entry.refresh = request;
    return request;
  }

  loadMoreActive(): Promise<InboxSnapshot> {
    const entry = this.entries.get(this.activeKey);
    if (!entry) return Promise.resolve(empty(''));
    if (entry.more) return entry.more;
    if (entry.data.refreshing && entry.refresh) return entry.refresh;
    if (!entry.data.loaded || entry.data.exhausted) return Promise.resolve(this.view(entry));
    entry.more = this.read(entry, true).finally(() => { entry.more = undefined; });
    return entry.more;
  }

  private async read(entry: Entry, more: boolean): Promise<InboxSnapshot> {
    const { ctx, data, revision } = entry;
    const query = this.query(entry);
    const last = data.rows.at(-1);
    const cursor = data.nextCursor;
    if (more) {
      query.fallback = true;
      query.beforeTime = cursor?.beforeTime ?? last?.receivedAt;
      query.beforeId = cursor?.beforeId ?? last?.id;
      data.loadingMore = true;
      data.moreError = null;
    } else {
      if (last) query.limit = Math.min(MAX_PAGE, Math.max(query.limit ?? 0, new Set(data.rows.map(threadKey)).size));
      data.loading = !data.loaded;
      data.refreshing = data.loaded;
      data.error = null;
    }
    const writes: Mutation[] = [];
    entry.reads.add(writes);
    this.notify(data.key, more ? 'more-start' : 'refresh-start');
    try {
      const res = await this.options.list(query);
      if (this.entries.get(data.key) !== entry) return empty(data.key);
      // A replacement page may have advanced or removed this boundary.
      if (more && data.nextCursor !== cursor) return this.view(entry);
      const raw = res.threads?.length ? res.threads.flatMap((thread) => thread.messages) : res.messages ?? [];
      const seen = new Set(more ? data.rows.map((row) => row.id) : []);
      let fresh = raw.filter(({ id }) => !seen.has(id) && seen.add(id)).map((row) => ({
        ...row, mailboxName: row.mailboxName || ctx.mailboxName || '', mailboxEmail: row.mailboxEmail || ctx.mailboxEmail || ''
      }));
      for (const mutation of writes) fresh = update(fresh, ctx.filter, mutation);
      const units = res.threads?.length || raw.length;
      const keep = !more && !res.exhausted && res.nextCursor && units >= (query.limit ?? MAX_PAGE)
        ? olderThreads(data.rows, raw, res.nextCursor) : [];
      // Cache-only refreshes can omit exhaustion even after a provider page
      // confirmed the end. Reuse that result only for the same boundary.
      const sameBoundary = data.loaded && data.exhausted && !more && !data.providerErrors.length
        && (cursor?.beforeId ?? last?.id) === (res.nextCursor?.beforeId ?? fresh.at(-1)?.id)
        && (cursor?.beforeTime ?? last?.receivedAt) === (res.nextCursor?.beforeTime ?? fresh.at(-1)?.receivedAt);
      data.rows = more ? data.rows.concat(fresh) : fresh.concat(keep);
      if (!keep.length) {
        data.nextCursor = res.nextCursor ?? (more ? cursor : null);
        data.exhausted = Boolean(res.exhausted || sameBoundary);
      }
      data.moreError = null;
      data.providerErrors = res.providerErrors ?? [];
      if (data.providerErrors.length) data.exhausted = false;
      data.stalled = more && !fresh.length && !data.exhausted;
      if (!more) {
        data.loaded = true;
        data.loadedAt = this.now();
        data.dirty = entry.revision !== revision;
      }
      this.prune();
    } catch (error) {
      if (more) data.moreError = error;
      else {
        data.error = error;
        data.dirty = true;
      }
    } finally {
      entry.reads.delete(writes);
      if (more) data.loadingMore = false;
      else data.loading = data.refreshing = false;
      if (this.entries.get(data.key) === entry) this.notify(data.key, more ? 'more' : 'refresh');
    }
    return this.entries.get(data.key) === entry ? this.view(entry) : empty(data.key);
  }

  optimisticActive(ids: string[], op: string) {
    const entry = this.entries.get(this.activeKey);
    if (!entry || !ids.length || (!FLAGS.has(op) && !REMOVE.has(op))) return null;
    const mutation = { ids: new Set(ids), op };
    entry.pending.add(mutation);
    this.notify(entry.data.key, 'optimistic');
    const settle = (commit: boolean, subset?: string[]) => {
      if (this.entries.get(entry.data.key) !== entry) return;
      const done = new Set((subset ?? [...mutation.ids]).filter((id) => mutation.ids.delete(id)));
      if (!mutation.ids.size) entry.pending.delete(mutation);
      if (commit) entry.data.rows = update(entry.data.rows, entry.ctx.filter, { ids: done, op });
      this.notify(entry.data.key, commit ? 'commit' : 'rollback');
    };
    return { commit: (ids?: string[]) => settle(true, ids), rollback: (ids?: string[]) => settle(false, ids) };
  }

  private handleEvent(event: ResourceEvent) {
    const { kind, mailboxId, ids, op } = event;
    if (kind === 'reset' || (kind === 'purge' && !mailboxId && op !== 'body')) {
      this.deactivate();
      this.entries.clear();
      this.defaultLimit = undefined;
      this.notify('', kind);
      return;
    }
    if (op === 'receipt' || op === 'body') return;
    if (kind !== 'mail' && kind !== 'mailboxes' && kind !== 'messages' && kind !== 'purge') return;
    const mutation = ids?.length && op ? { op, ids: new Set(ids) } : null;
    for (const [key, entry] of this.entries) {
      if (mailboxId && entry.ctx.mailboxId && mailboxId !== entry.ctx.mailboxId) continue;
      if (kind === 'purge') {
        this.entries.delete(key);
        continue;
      }
      const { data, ctx } = entry;
      if (mutation) {
        for (const writes of entry.reads) writes.push(mutation);
        if (data.rows.some((row) => mutation.ids.has(row.id))) {
          data.rows = update(data.rows, ctx.filter, mutation);
          this.notify(key, 'mutation');
        }
        if (FLAGS.has(mutation.op)) {
          const filter = mutation.op === 'flag' || mutation.op === 'unflag' ? 'flagged' : 'unread';
          if (ctx.filter !== filter) continue;
        }
      }
      data.dirty = true;
      entry.revision++;
      if (kind === 'messages' && key === this.activeKey && !this.calibration) {
        this.calibration = setTimeout(() => {
          this.calibration = undefined;
          if (typeof document !== 'undefined' && document.hidden) return;
          if (this.entries.get(this.activeKey)?.data.dirty) void this.revalidateActive();
        }, this.options.calibrationDelayMs ?? 120);
      }
    }
  }

  // The visible list must remain pageable even beyond the cache budget. Evict
  // older contexts first; a single oversized list is released on navigation.
  private prune() {
    let count = 0;
    for (const { data } of this.entries.values()) count += data.rows.length;
    for (const [key, entry] of this.entries) {
      if (this.entries.size <= (this.options.maxContexts ?? 20) && count <= (this.options.maxRows ?? 5000)) break;
      if (key === this.activeKey) continue;
      count -= entry.data.rows.length;
      this.entries.delete(key);
    }
  }
}
