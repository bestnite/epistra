// Bounded in-memory cache for message details opened in the reader.
// Module-scoped so invalidation works while the pane is unmounted. Temporary
// grants, one-time remote state and blobs never enter the cache.
import type { MessageDetail, ReaderSettings, SettingsResponse } from '$lib/api';
import { resources } from '$lib/resources.svelte';

export const DEFAULT_READER_SETTINGS: Readonly<ReaderSettings> = Object.freeze({
  showUnsub: true,
  showCode: true,
  showSender: true,
  showSummaryAction: true,
  oneClick: true,
  codeDetect: true,
  markReadPolicy: 'delay',
  markReadDelay: 2,
  askExternal: false,
  warnLinks: true,
  receiptPolicy: 'never',
  dateFormat: 'yyyy-MM-dd HH:mm',
  relativeDates: true,
  timeZone: ''
});

export const READER_CACHE_MAX_ENTRIES = 50;
export const READER_CACHE_MAX_BYTES = 32 * 1024 * 1024;
export const READER_CACHE_FRESH_MS = 60_000;

export interface ReaderCacheHit {
  detail: MessageDetail;
  settings: ReaderSettings;
  fresh: boolean;
}

interface CacheEntry {
  id: string;
  mailboxId: string;
  detail: MessageDetail;
  settings: ReaderSettings;
  bytes: number;
  freshUntil: number;
}

const entries = new Map<string, CacheEntry>();
const pending = new Map<string, Promise<MessageDetail>>();
let totalBytes = 0;
let generation = 0;
const encoder = typeof TextEncoder !== 'undefined' ? new TextEncoder() : null;

function cloneDetail(detail: MessageDetail): MessageDetail {
  try {
    return structuredClone(detail);
  } catch {
    return JSON.parse(JSON.stringify(detail)) as MessageDetail;
  }
}

function estimateBytes(value: unknown): number {
  let text: string;
  try {
    text = JSON.stringify(value) ?? '';
  } catch {
    return READER_CACHE_MAX_BYTES + 1;
  }
  return encoder ? encoder.encode(text).byteLength : text.length * 2;
}

function removeEntry(id: string): void {
  const entry = entries.get(id);
  if (!entry) return;
  entries.delete(id);
  totalBytes = Math.max(0, totalBytes - entry.bytes);
}

function clearInternal(): void {
  pending.clear();
  entries.clear();
  totalBytes = 0;
  generation += 1;
}

function invalidateScope(mailboxId?: string): void {
  if (!mailboxId) {
    clearInternal();
    return;
  }
  for (const [id, entry] of Array.from(entries)) {
    if (entry.mailboxId === mailboxId) removeEntry(id);
  }
  // A not-yet-resolved detail has no known mailbox scope.
  pending.clear();
  generation += 1;
}

export function readDetail(id: string, load: (id: string) => Promise<MessageDetail>) {
  const previous = pending.get(id);
  if (previous) return previous;
  const request = load(id).finally(() => {
    if (pending.get(id) === request) pending.delete(id);
  });
  pending.set(id, request);
  return request;
}

export function normalizeReaderSettings(raw: unknown): ReaderSettings {
  const source = raw && typeof raw === 'object' ? (raw as Record<string, unknown>) : {};
  const d = DEFAULT_READER_SETTINGS;
  const bool = (key: string, fallback: boolean) => typeof source[key] === 'boolean' ? source[key] as boolean : fallback;
  const str = (key: string, fallback: string) => typeof source[key] === 'string' ? source[key] as string : fallback;
  const num = (key: string, fallback: number) => {
    const value = Number(source[key]);
    return Number.isFinite(value) ? value : fallback;
  };
  return {
    showUnsub: bool('showUnsub', d.showUnsub),
    showCode: bool('showCode', d.showCode),
    showSender: bool('showSender', d.showSender),
    showSummaryAction: bool('showSummaryAction', d.showSummaryAction),
    oneClick: bool('oneClick', d.oneClick),
    codeDetect: bool('codeDetect', d.codeDetect),
    markReadPolicy: str('markReadPolicy', d.markReadPolicy),
    markReadDelay: num('markReadDelay', d.markReadDelay),
    askExternal: bool('askExternal', d.askExternal),
    warnLinks: bool('warnLinks', d.warnLinks),
    receiptPolicy: str('receiptPolicy', d.receiptPolicy),
    dateFormat: str('dateFormat', d.dateFormat),
    relativeDates: bool('relativeDates', d.relativeDates),
    timeZone: str('timeZone', d.timeZone)
  };
}

function settingsValue(resp: SettingsResponse | null | undefined, key: string, fallback: unknown): unknown {
  const item = resp?.snapshot?.items?.[key];
  if (item && item.value !== undefined) return item.value;
  const def = resp?.definitions?.find((entry) => entry.key === key);
  if (def && def.value !== undefined) return def.value;
  return fallback;
}

export function effectiveFromSettings(resp: SettingsResponse | null | undefined): ReaderSettings {
  if (!resp) return { ...DEFAULT_READER_SETTINGS };
  const b = (key: string, fallback: boolean) => Boolean(settingsValue(resp, key, fallback));
  const s = (key: string, fallback: string) => String(settingsValue(resp, key, fallback) ?? fallback);
  const n = (key: string, fallback: number) => {
    const value = Number(settingsValue(resp, key, fallback));
    return Number.isFinite(value) ? value : fallback;
  };
  return {
    showUnsub: b('reader.showUnsubscribe', true),
    showCode: b('reader.showCodeCopy', true),
    showSender: b('reader.showSenderActions', true),
    showSummaryAction: b('reader.showSummaryAction', true),
    oneClick: b('reader.oneClickUnsubscribe', true),
    codeDetect: b('reader.codeDetection', true),
    markReadPolicy: s('reading.markReadPolicy', 'delay'),
    markReadDelay: n('reading.markReadDelaySeconds', 2),
    askExternal: b('privacy.askBeforeExternalLinks', false),
    warnLinks: b('privacy.warnSuspiciousLinks', true),
    receiptPolicy: s('privacy.receiptPolicy', 'never'),
    dateFormat: s('appearance.dateFormat', 'yyyy-MM-dd HH:mm'),
    relativeDates: b('appearance.relativeDates', true),
    timeZone: s('appearance.timeZone', '')
  };
}

export function readerSettingsFromDetail(detail: MessageDetail | null | undefined): ReaderSettings | null {
  const raw = detail?.readerSettings;
  if (!raw || typeof raw !== 'object') return null;
  return normalizeReaderSettings(raw);
}

export async function fetchReaderSettings(mailboxId?: string, force = false): Promise<ReaderSettings | null> {
  try {
    return effectiveFromSettings(await resources.getSettings(mailboxId, force));
  } catch {
    return null;
  }
}

export function isCacheableDetail(detail: MessageDetail | null | undefined): boolean {
  if (!detail?.message?.id || !detail.viewer) return false;
  if (detail.message.junk || detail.message.phishing) return false;
  if (detail.temporaryGrant === true) return false;
  const remote = detail.viewer.remote;
  if (remote?.sites?.some((site) => site.oneTimeGranted)) return false;
  if (remote?.images?.some((image) => (image.reason || '').toLowerCase().includes('one_time'))) return false;
  return true;
}

function applyMutation(ids: string[], op: string): void {
  if (!ids.length) return;
  if (ids.some((id) => pending.has(id))) generation++;
  const flagOnly = op === 'read' || op === 'unread' || op === 'flag' || op === 'unflag';
  for (const id of ids) {
    pending.delete(id);
    const entry = entries.get(id);
    if (!entry) continue;
    if (!flagOnly) {
      removeEntry(id);
      continue;
    }
    // Only the cache owns this copy. A flag edit must not extend the TTL
    // of a stale viewer or serialize a large HTML body on every click.
    const detail = entry.detail;
    if (op === 'read') detail.message.unread = false;
    else if (op === 'unread') detail.message.unread = true;
    else if (op === 'flag') detail.message.flagged = true;
    else if (op === 'unflag') detail.message.flagged = false;
  }
}

export function getCachedDetail(id: string): ReaderCacheHit | null {
  if (!id) return null;
  const entry = entries.get(id);
  if (!entry) return null;
  entries.delete(id);
  entries.set(id, entry);
  return {
    detail: cloneDetail(entry.detail),
    settings: { ...entry.settings },
    fresh: Date.now() < entry.freshUntil
  };
}

export function putCachedDetail(detail: MessageDetail, settings: ReaderSettings): boolean {
  const id = detail?.message?.id;
  if (!id) return false;
  if (!isCacheableDetail(detail)) {
    removeEntry(id);
    return false;
  }
  const copy = cloneDetail(detail);
  delete copy.temporaryGrant;
  const bytes = estimateBytes(copy);
  if (bytes > READER_CACHE_MAX_BYTES) {
    removeEntry(id);
    return false;
  }
  removeEntry(id);
  const entry: CacheEntry = {
    id,
    mailboxId: copy.message.mailboxId || '',
    detail: copy,
    settings: normalizeReaderSettings(settings),
    bytes,
    freshUntil: Date.now() + READER_CACHE_FRESH_MS
  };
  entries.set(id, entry);
  totalBytes += bytes;
  while (entries.size > READER_CACHE_MAX_ENTRIES || totalBytes > READER_CACHE_MAX_BYTES) {
    const oldest = entries.keys().next().value as string | undefined;
    if (!oldest || oldest === id) break;
    removeEntry(oldest);
  }
  return entries.has(id);
}

export function invalidateCachedMessage(id: string): void {
  if (pending.delete(id)) generation++;
  removeEntry(id);
}

export function clearReaderCache(): void {
  clearInternal();
}

export function readerCacheGeneration(): number {
  return generation;
}

export function isReaderCacheGenerationValid(value: number): boolean {
  return value === generation;
}

export function readerCacheStats(): { count: number; bytes: number } {
  return { count: entries.size, bytes: totalBytes };
}

resources.subscribe((event) => {
  if (event.kind === 'reset') {
    clearInternal();
    return;
  }
  if (event.kind === 'purge' || event.kind === 'settings' || event.kind === 'mailboxes') {
    invalidateScope(event.mailboxId);
    return;
  }
  if (event.kind === 'messages') {
    const ids = Array.isArray(event.ids) ? event.ids : [];
    if (!ids.length) {
      clearInternal();
      return;
    }
    applyMutation(ids, event.op || '');
    return;
  }
  if (event.kind === 'mail') {
    const ids = Array.isArray(event.ids) ? event.ids : [];
    const op = event.op || '';
    if (ids.length) {
      // Cross-tab mail events may carry ids without a mailboxId. Unknown ops
      // are treated as destructive so deleted/junk bodies are never reused.
      applyMutation(ids, op);
      return;
    }
    if (op === 'receipt') {
      for (const [id, entry] of Array.from(entries)) {
        const r = entry.detail.viewer.shortcuts?.receipt;
        if (r && r.requested && !r.alreadySent && (!event.mailboxId || entry.mailboxId === event.mailboxId)) removeEntry(id);
      }
      return;
    }
    const destructive = op === 'archive' || op === 'trash' || op === 'move'
      || op === 'junk' || op === 'not_junk' || op === 'add_label' || op === 'remove_label'
      || op === 'remove' || op === 'delete' || op === 'restore';
    if (destructive) {
      // Without ids we cannot tell which body was moved/deleted/junked, so
      // never reuse cached bodies from the affected scope.
      invalidateScope(event.mailboxId);
      return;
    }
    // Sync and periodic fallback only expire freshness for the affected
    // mailbox; unrelated mailboxes and unscoped events keep their cache.
    if (event.mailboxId) {
      for (const entry of entries.values()) {
        if (entry.mailboxId === event.mailboxId) entry.freshUntil = 0;
      }
    }
  }
});
