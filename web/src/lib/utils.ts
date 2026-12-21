import clsx, { type ClassValue } from 'clsx';
import { twMerge } from 'tailwind-merge';

export function cn(...inputs: ClassValue[]): string {
  return twMerge(clsx(inputs));
}

/** Only local absolute paths are accepted for post-login navigation. */
export function safeNext(raw: string | null | undefined, fallback = '/'): string {
  if (!raw) return fallback;
  let next = raw.trim();
  if (!next.startsWith('/') || next.startsWith('//') || next.includes('\\')) return fallback;
  if (next.startsWith('/login') || next.startsWith('/setup') || next.startsWith('/recovery')) return fallback;
  if (!/^\/(?:$|[?](?:.*)?$|(?:search|compose|drafts|settings|open)(?:\/|\?|$))/.test(next)) {
    // Permit root queries and known local routes only.
    if (!next.startsWith('/?')) return fallback;
  }
  return next;
}

export function isLocalNotificationPath(path: string): boolean {
  return path === '/' || path.startsWith('/?');
}

export function isEmail(value: string): boolean {
  const v = value.trim();
  if (!v || v.length > 254) return false;
  return /^[^\s@<>()",;:]+@[^\s@<>()",;:]+\.[^\s@<>()",;:]+$/.test(v);
}

export function parseAddressList(input: string): string[] {
  return input
    .split(/[,\n;]+/)
    .map((s) => s.trim())
    .filter(Boolean);
}

export function formatBytes(bytes: number): string {
  if (!Number.isFinite(bytes) || bytes < 0) return '0 B';
  if (bytes < 1024) return `${bytes} B`;
  const units = ['KB', 'MB', 'GB'];
  let value = bytes / 1024;
  let unit = 0;
  while (value >= 1024 && unit < units.length - 1) {
    value /= 1024;
    unit++;
  }
  return `${value >= 10 ? value.toFixed(0) : value.toFixed(1)} ${units[unit]}`;
}

const pad = (n: number) => String(n).padStart(2, '0');
const MONTHS = ['Jan', 'Feb', 'Mar', 'Apr', 'May', 'Jun', 'Jul', 'Aug', 'Sep', 'Oct', 'Nov', 'Dec'];

/** Formats a date according to the appearance.dateFormat setting tokens. */
export function formatDate(iso: string | Date | undefined, pattern = 'yyyy-MM-dd HH:mm', timeZone = ''): string {
  if (!iso) return '';
  const date = iso instanceof Date ? iso : new Date(iso);
  if (Number.isNaN(date.getTime())) return '';
  let parts: Record<string, string>;
  try {
    const fmt = new Intl.DateTimeFormat('en-US', {
      timeZone: timeZone || undefined,
      year: 'numeric',
      month: '2-digit',
      day: '2-digit',
      hour: '2-digit',
      minute: '2-digit',
      hourCycle: 'h23'
    });
    const map: Record<string, string> = {};
    for (const p of fmt.formatToParts(date)) map[p.type] = p.value;
    parts = {
      yyyy: map.year,
      MM: map.month,
      dd: map.day,
      HH: map.hour === '24' ? '00' : map.hour,
      mm: map.minute,
      MMM: MONTHS[date.getMonth()] ?? ''
    };
  } catch {
    parts = {
      yyyy: String(date.getFullYear()),
      MM: pad(date.getMonth() + 1),
      dd: pad(date.getDate()),
      HH: pad(date.getHours()),
      mm: pad(date.getMinutes()),
      MMM: MONTHS[date.getMonth()] ?? ''
    };
  }
  return pattern
    .replace(/yyyy/g, parts.yyyy ?? '')
    .replace(/MMM/g, parts.MMM ?? '')
    .replace(/MM/g, parts.MM ?? '')
    .replace(/dd/g, parts.dd ?? '')
    .replace(/HH/g, parts.HH ?? '')
    .replace(/mm/g, parts.mm ?? '');
}

/** Recent messages (younger than this) may use relative time labels. */
export const RECENT_MESSAGE_WINDOW_MS = 7 * 24 * 60 * 60 * 1000;

function timestampOf(iso: string | Date | undefined): number {
  if (!iso) return Number.NaN;
  return (iso instanceof Date ? iso : new Date(iso)).getTime();
}

export function formatRelative(iso: string | Date | undefined, now = Date.now(), locale = 'zh-CN'): string {
  const t = timestampOf(iso);
  if (Number.isNaN(t)) return '';
  const age = Math.max(0, Math.floor((now - t) / 1000));
  let rtf: Intl.RelativeTimeFormat;
  try {
    rtf = new Intl.RelativeTimeFormat(locale, { numeric: 'auto' });
  } catch {
    rtf = new Intl.RelativeTimeFormat(undefined, { numeric: 'auto' });
  }
  if (age < 60) return rtf.format(0, 'second');
  if (age < 3600) return rtf.format(-Math.floor(age / 60), 'minute');
  if (age < 86400) return rtf.format(-Math.floor(age / 3600), 'hour');
  return rtf.format(-Math.floor(age / 86400), 'day');
}

/** Formats message dates, using relative labels for recent mail when enabled. */
export function formatMessageDate(
  iso: string | Date | undefined,
  relative: boolean,
  pattern = 'yyyy-MM-dd HH:mm',
  timeZone = '',
  now = Date.now(),
  locale = 'zh-CN'
): string {
  const t = timestampOf(iso);
  if (relative && !Number.isNaN(t)) {
    const age = now - t;
    if (age >= 0 && age < RECENT_MESSAGE_WINDOW_MS) {
      return formatRelative(iso, now, locale);
    }
  }
  return formatDate(iso, pattern, timeZone);
}

export function initials(name: string, email = ''): string {
  const source = name.trim() || email.trim();
  if (!source) return '?';
  const parts = source.split(/[\s._-]+/).filter(Boolean);
  return (parts[0]?.[0] ?? '?').toUpperCase() + (parts.length > 1 ? (parts[parts.length - 1]?.[0] ?? '').toUpperCase() : '');
}

export function formatMailboxLabel(name?: string | null, email?: string | null): string {
  const n = (name || '').trim();
  const e = (email || '').trim();
  if (!n) return e;
  if (!e || n.toLowerCase() === e.toLowerCase()) return n;
  return `${n} · ${e}`;
}

export function formatSenderLine(name?: string | null, email?: string | null): string {
  const n = (name || '').trim();
  const e = (email || '').trim();
  if (!e) return n;
  if (!n || n.toLowerCase() === e.toLowerCase()) return e;
  return `${n} <${e}>`;
}

export function normalizeHost(host: string): string {
  return host.trim().toLowerCase().replace(/\.$/, '');
}

export function isHttpUrl(raw: string): boolean {
  try {
    const u = new URL(raw);
    return u.protocol === 'http:' || u.protocol === 'https:';
  } catch {
    return false;
  }
}

export function safeOpenExternal(raw: string): boolean {
  if (!isHttpUrl(raw)) return false;
  window.open(raw, '_blank', 'noopener,noreferrer');
  return true;
}

export async function copyText(text: string): Promise<boolean> {
  try {
    if (navigator.clipboard?.writeText) {
      await navigator.clipboard.writeText(text);
      return true;
    }
  } catch {
    // fall through to legacy copy
  }
  try {
    const ta = document.createElement('textarea');
    ta.value = text;
    ta.setAttribute('readonly', '');
    ta.style.position = 'fixed';
    ta.style.opacity = '0';
    document.body.appendChild(ta);
    ta.select();
    const ok = document.execCommand('copy');
    document.body.removeChild(ta);
    return ok;
  } catch {
    return false;
  }
}

export function isTouchDevice(): boolean {
  return typeof window !== 'undefined' && window.matchMedia('(pointer: coarse)').matches;
}

export function uuid(): string {
  if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') return crypto.randomUUID();
  return `id-${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 10)}`;
}

export function sanitizeFilename(name: string): string {
  return name.replace(/[\\/:*?"<>|\u0000-\u001f]/g, '_').slice(0, 140) || 'download';
}

export function extractDomain(email: string): string {
  const at = email.lastIndexOf('@');
  return at >= 0 ? email.slice(at + 1).trim().toLowerCase() : '';
}

export function isSafeLocalHref(href: string): boolean {
  return href.startsWith('/') && !href.startsWith('//') && !href.includes('\\');
}

export function downloadBlob(blob: Blob, filename: string): void {
  const url = URL.createObjectURL(blob);
  const a = document.createElement('a');
  a.href = url;
  a.download = sanitizeFilename(filename);
  a.rel = 'noopener';
  document.body.appendChild(a);
  a.click();
  a.remove();
  setTimeout(() => URL.revokeObjectURL(url), 1000);
}

/** Deep-compare two JSON values regardless of object key order. */
export function jsonEqual(a: unknown, b: unknown): boolean {
  if (a === b) return true;
  if (a === null || b === null || typeof a !== 'object' || typeof b !== 'object') return false;
  if (Array.isArray(a) || Array.isArray(b)) {
    if (!Array.isArray(a) || !Array.isArray(b) || a.length !== b.length) return false;
    return a.every((item, index) => jsonEqual(item, b[index]));
  }
  const left = a as Record<string, unknown>;
  const right = b as Record<string, unknown>;
  const keys = Object.keys(left);
  if (keys.length !== Object.keys(right).length) return false;
  return keys.every((key) => Object.prototype.hasOwnProperty.call(right, key) && jsonEqual(left[key], right[key]));
}
