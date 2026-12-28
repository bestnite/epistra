import { api, invalidatePageRequests } from './api/endpoints';
import { apiHooks, type ResourceChange, type ResourceEvent } from './api/runtime';
import type { MailboxView, SettingsResponse } from './api/types';
import { ResourceSlot } from './resource-slot';

export type { ResourceEvent } from './api/runtime';

const MAILBOX_TTL = 60_000;
const SETTINGS_TTL = 300_000;

class SessionResources {
  epoch = 0;
  draftRevision = 0;
  draftCount = $state(0);
  mailboxes = $state.raw<MailboxView[] | null>(null);
  private boxes = new ResourceSlot<MailboxView[]>(MAILBOX_TTL, (list) => { this.mailboxes = list; });
  private settings = new Map<string, ResourceSlot<SettingsResponse>>();
  private listeners = new Set<(event: ResourceEvent) => void>();
  private channel?: BroadcastChannel;
  private countPending?: Promise<void>;
  private countsTimer?: ReturnType<typeof setTimeout>;
  private countsScopes = new Set<string>();
  private countDirty = false;

  constructor() {
    apiHooks.sessionEpoch = () => this.epoch;
    apiHooks.onChange = (change) => this.invalidate(change);
  }

  // Broadcast invalidations, never messages, settings, identifiers of sessions,
  // or credentials. A tab always loads the actual values with its own session.
  connect(onLogout: () => void) {
    if (typeof BroadcastChannel === 'undefined') return;
    try {
      this.channel = new BroadcastChannel('mail-resource-changes');
      this.channel.onmessage = ({ data }) => {
        if (data?.kind === 'reset') return onLogout();
        if (['mailboxes', 'purge', 'settings', 'drafts', 'mail', 'mutations'].includes(data?.kind)) {
          this.apply({ kind: data.kind, mailboxId: data.mailboxId, op: data.op, ids: data.ids });
        }
      };
    } catch {
      // Storage-partition restrictions must not prevent login.
    }
  }

  reset(notify = false) {
    this.epoch++;
    if (notify) this.broadcast({ kind: 'reset' });
    clearTimeout(this.countsTimer);
    this.countsTimer = undefined;
    this.countsScopes.clear();
    this.countDirty = false;
    this.channel?.close();
    this.channel = undefined;
    this.boxes.clear();
    this.mailboxes = null;
    this.draftCount = 0;
    this.draftRevision++;
    this.countPending = undefined;
    for (const slot of this.settings.values()) slot.clear();
    this.settings.clear();
    invalidatePageRequests();
    this.emit({ kind: 'reset' });
  }

  subscribe(listener: (event: ResourceEvent) => void) {
    this.listeners.add(listener);
    return () => { this.listeners.delete(listener); };
  }

  private emit(event: ResourceEvent) {
    for (const listener of this.listeners) {
      try { listener(event); } catch (error) {
        // A view error must never turn a successful write into a failed one.
        console.error('Resource listener failed', error);
      }
    }
  }

  private scope(key: string) {
    let slot = this.settings.get(key);
    if (!slot) {
      slot = new ResourceSlot<SettingsResponse>(SETTINGS_TTL);
      this.settings.set(key, slot);
    }
    return slot;
  }

  peekSettings(mailboxId = '') {
    return this.settings.get(mailboxId)?.value;
  }

  getSettings(mailboxId = '', force = false) {
    return this.scope(mailboxId).read(() => api.settings.get(mailboxId || undefined), force);
  }

  get mailboxRevision() { return this.boxes.version; }

  setMailboxes(list: MailboxView[]) {
    this.boxes.set([...list].sort(byOrder));
  }

  async getFolders(id: string, force = false) {
    const folders = this.boxes.value?.find((m) => m.id === id)?.folders;
    // The dedicated endpoint also discovers folders when the local store is empty.
    if (!force && this.boxes.fresh && folders?.length) return folders;
    return (await api.mailboxes.folders(id)).folders || [];
  }

  async getMailboxes(force = false) {
    const epoch = this.epoch;
    const list = await this.boxes.read(async () => {
      const rows = await api.mailboxes.list();
      // Only older servers omit embedded folders. Don't serialize fallbacks.
      return Promise.all(rows.sort(byOrder).map(async (row) => {
        if (row.folders) return row;
        const res = await api.mailboxes.folders(row.id).catch(() => null);
        return { ...row, folders: res?.folders || [] };
      }));
    }, force);
    if (epoch !== this.epoch) throw new Error('Session expired');
    return [...list];
  }

  setDraftCount(count: number) {
    if (Number.isSafeInteger(count) && count >= 0) this.draftCount = count;
  }

  private queueMailboxCounts(mailboxId?: string) {
    if (!this.mailboxes) {
      this.boxes.invalidate();
      return;
    }
    this.countsScopes.add(mailboxId || '');
    this.scheduleMailboxCounts();
  }

  // Serialize batches so a late mailbox response cannot overwrite newer counts.
  private scheduleMailboxCounts() {
    if (this.countsTimer || !this.countsScopes.size) return;
    const epoch = this.epoch;
    this.countsTimer = setTimeout(async () => {
      const [id] = this.countsScopes;
      const single = id && this.countsScopes.size === 1;
      this.countsScopes.clear();
      const version = this.boxes.version;
      try {
        if (document.hidden || !single || !this.boxes.fresh || this.boxes.loading) {
          this.boxes.invalidate();
          if (!document.hidden) await this.getMailboxes();
          return;
        }
        const row = await api.mailboxes.get(id);
        if (this.boxes.version !== version || !this.mailboxes || this.countsScopes.has(id)) return;
        this.boxes.replace(this.mailboxes.map((m) => m.id === id ? row : m));
      } catch {
        if (this.boxes.version === version) this.boxes.invalidate();
      } finally {
        if (this.epoch === epoch) {
          this.countsTimer = undefined;
          this.scheduleMailboxCounts();
        }
      }
    }, 600);
  }

  private reconcileCount() {
    if (document.hidden) {
      this.countDirty = true;
      return;
    }
    this.countDirty = false;
    if (this.countPending) return;
    const revision = this.draftRevision;
    const request = api.drafts.count().then(({ count }) => {
      if (revision === this.draftRevision) this.setDraftCount(count);
    }).catch(() => { /* The next summary will retry. */ }).finally(() => {
      if (this.countPending !== request) return;
      this.countPending = undefined;
      if (revision !== this.draftRevision) this.reconcileCount();
    });
    this.countPending = request;
  }

  invalidate(change: ResourceChange) {
    this.apply(change);
    const { kind, mailboxId, op } = change;
    if (kind === 'resume' || kind === 'mail' || kind === 'reset') return;
    this.broadcast({ kind: kind === 'messages' ? 'mail' : kind, mailboxId, op, ids: change.ids && [...change.ids] });
  }

  private broadcast(event: ResourceEvent) {
    try { this.channel?.postMessage(event); } catch { /* Cross-tab hints are best effort. */ }
  }

  private apply(change: ResourceChange) {
    const { kind, mailboxId, op, settings, draftDelta } = change;
    if (kind === 'settings' && op !== 'privacy') {
      // A global change also affects all inherited mailbox values.
      for (const [id, slot] of this.settings) {
        if (!mailboxId || mailboxId === id) slot.invalidate();
      }
      if (settings) this.scope(mailboxId || '').set(settings);
    }
    if (kind === 'resume' && this.countDirty) this.reconcileCount();
    if ((kind === 'purge' && op !== 'body') || kind === 'mailboxes' || kind === 'mail' || kind === 'messages') {
      invalidatePageRequests();
      if (op !== 'receipt' && op !== 'flag' && op !== 'unflag') {
        if (kind === 'messages' || change.ids?.length) this.queueMailboxCounts(mailboxId);
        else this.boxes.invalidate();
      }
    }
    if (kind === 'purge' && op === 'remove' && mailboxId) {
      this.settings.get(mailboxId)?.clear();
      this.settings.delete(mailboxId);
      if (this.mailboxes) {
        this.setMailboxes(this.mailboxes.filter((m) => m.id !== mailboxId));
        this.boxes.invalidate();
      }
    }
    if (kind === 'drafts' || op === 'remove') {
      this.draftRevision++;
      if (draftDelta) this.setDraftCount(Math.max(0, this.draftCount + draftDelta));
      // Other tabs and idempotent sends do not have a reliable count delta.
      if (!draftDelta || op === 'sent') this.reconcileCount();
    }
    this.emit(change);
  }
}

function byOrder(a: MailboxView, b: MailboxView) {
  return (a.sortOrder || 0) - (b.sortOrder || 0);
}

export const resources = new SessionResources();
