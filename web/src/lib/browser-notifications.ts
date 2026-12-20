// Browser notification helpers: Notification API previews while a Mail page
// is open and Web Push subscriptions registered as notification destinations.
import { api, type Destination, type MessageRow } from '$lib/api';
import { router } from '$lib/router.svelte';
import { t } from '$lib/i18n/index.svelte';

const FOREGROUND_KEY = 'mail.browserNotify.enabled';
const CLIENT_ID_KEY = 'mail.browserNotify.clientId';
const PUSH_ACTIVE_KEY = 'mail.browserNotify.pushActive';
export const BROWSER_NOTIFY_STATE_EVENT = 'mail:browser-notify-state';
const POLL_MS = 30000;
const WATERLINE_SKEW_MS = 60000;
const MAX_INDIVIDUAL_NOTIFICATIONS = 3;

export type NotificationPermissionState = NotificationPermission | 'unsupported';
export type EnableResult = 'ok' | 'unsupported' | 'denied' | 'dismissed' | 'failed';
export interface WebPushEnableResult {
  ok: boolean;
  error?: EnableResult | 'incomplete';
  detail?: string;
  destination?: Destination;
}

export function browserSupportsNotifications(): boolean {
  return typeof window !== 'undefined' && 'Notification' in window;
}

export function notificationPermission(): NotificationPermissionState {
  if (!browserSupportsNotifications()) return 'unsupported';
  return Notification.permission;
}

export function foregroundPreferenceEnabled(): boolean {
  try {
    return localStorage.getItem(FOREGROUND_KEY) === '1';
  } catch {
    return false;
  }
}

export function foregroundNotificationsActive(): boolean {
  return foregroundPreferenceEnabled() && notificationPermission() === 'granted';
}

export function pushSupportedHere(): boolean {
  return typeof window !== 'undefined' && window.isSecureContext &&
    'serviceWorker' in navigator && 'PushManager' in window && 'Notification' in window;
}

export function pushActiveHere(): boolean {
  try {
    return localStorage.getItem(PUSH_ACTIVE_KEY) === '1';
  } catch {
    return false;
  }
}

function setPushActiveFlag(active: boolean): void {
  try {
    if (active) localStorage.setItem(PUSH_ACTIVE_KEY, '1');
    else localStorage.removeItem(PUSH_ACTIVE_KEY);
  } catch {
    // Storage unavailable — the in-memory flag still governs this page.
  }
  notifyBrowserNotifyStateChanged();
}

function notifyBrowserNotifyStateChanged(): void {
  if (typeof window !== 'undefined') window.dispatchEvent(new Event(BROWSER_NOTIFY_STATE_EVENT));
}

export function browserClientId(): string {
  try {
    const existing = localStorage.getItem(CLIENT_ID_KEY);
    if (existing && /^[A-Za-z0-9_-]{8,64}$/.test(existing)) return existing;
  } catch {
    // Fall through and generate an id.
  }
  let id = '';
  try {
    if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
      id = crypto.randomUUID();
    } else {
      const bytes = new Uint8Array(16);
      crypto.getRandomValues(bytes);
      id = Array.from(bytes, (b) => b.toString(16).padStart(2, '0')).join('');
    }
  } catch {
    id = `browser-${Date.now()}-${Math.floor(Math.random() * 1e9)}`;
  }
  try {
    localStorage.setItem(CLIENT_ID_KEY, id);
  } catch {
    // Storage unavailable — the id lives for this page only.
  }
  return id;
}

export function deviceLabel(): string {
  const ua = typeof navigator !== 'undefined' ? navigator.userAgent : '';
  let browser = 'Browser';
  if (/Edg\//.test(ua)) browser = 'Edge';
  else if (/Firefox\//.test(ua)) browser = 'Firefox';
  else if (/Chrome\//.test(ua)) browser = 'Chrome';
  else if (/Safari\//.test(ua)) browser = 'Safari';
  let os = 'Device';
  if (/Android/.test(ua)) os = 'Android';
  else if (/iPhone|iPad|iPod/.test(ua)) os = 'iOS';
  else if (/Windows/.test(ua)) os = 'Windows';
  else if (/Mac OS X/.test(ua)) os = 'macOS';
  else if (/Linux/.test(ua)) os = 'Linux';
  return `${browser} · ${os}`;
}

export async function ensureServiceWorker(): Promise<ServiceWorkerRegistration | null> {
  if (typeof window === 'undefined' || !window.isSecureContext || !('serviceWorker' in navigator)) return null;
  try {
    const existing = await navigator.serviceWorker.getRegistration('/');
    if (existing) return existing;
    return await navigator.serviceWorker.register('/sw.js', { scope: '/' });
  } catch {
    return null;
  }
}

function urlBase64ToUint8Array(base64: string): Uint8Array<ArrayBuffer> {
  const padding = '='.repeat((4 - (base64.length % 4)) % 4);
  const normalized = (base64 + padding).replace(/-/g, '+').replace(/_/g, '/');
  const raw = atob(normalized);
  const bytes = new Uint8Array(raw.length);
  for (let i = 0; i < raw.length; i += 1) bytes[i] = raw.charCodeAt(i);
  return bytes;
}

async function showNotification(title: string, body: string, url: string, tag?: string): Promise<boolean> {
  if (notificationPermission() !== 'granted') return false;
  const options: NotificationOptions = {
    body,
    icon: '/icon-192.png',
    badge: '/icon-192.png',
    tag,
    data: { url }
  };
  if ('serviceWorker' in navigator) {
    try {
      const reg = await navigator.serviceWorker.getRegistration('/');
      if (reg && reg.active) {
        await reg.showNotification(title, options);
        return true;
      }
    } catch {
      // Fall back to the page Notification constructor.
    }
  }
  try {
    const notification = new Notification(title, options);
    notification.onclick = () => {
      window.focus();
      router.navigate(url);
      notification.close();
    };
    return true;
  } catch {
    return false;
  }
}

export async function showTestBrowserNotification(): Promise<boolean> {
  if (notificationPermission() !== 'granted') return false;
  const unique = `fg-test-${Date.now()}`;
  return showNotification(t('browserNotify.testTitle'), t('browserNotify.testBody'), '/', unique);
}

export async function enableForegroundNotifications(): Promise<EnableResult> {
  if (!browserSupportsNotifications()) return 'unsupported';
  let permission = Notification.permission;
  if (permission === 'default') {
    try {
      permission = await Notification.requestPermission();
    } catch {
      notifyBrowserNotifyStateChanged();
      return 'failed';
    }
  }
  if (permission === 'default') {
    notifyBrowserNotifyStateChanged();
    return 'dismissed';
  }
  if (permission !== 'granted') {
    notifyBrowserNotifyStateChanged();
    return 'denied';
  }
  try {
    localStorage.setItem(FOREGROUND_KEY, '1');
  } catch {
    // Still consumer-visible for this page.
  }
  await ensureServiceWorker();
  restartBrowserNotificationWatcher();
  notifyBrowserNotifyStateChanged();
  return 'ok';
}

export function disableForegroundNotifications(): void {
  try {
    localStorage.removeItem(FOREGROUND_KEY);
  } catch {
    // Ignore storage failures.
  }
  restartBrowserNotificationWatcher();
  notifyBrowserNotifyStateChanged();
}

export async function enableWebPush(): Promise<WebPushEnableResult> {
  if (!pushSupportedHere()) return { ok: false, error: 'unsupported' };
  let permission = Notification.permission;
  if (permission === 'default') {
    try {
      permission = await Notification.requestPermission();
    } catch {
      notifyBrowserNotifyStateChanged();
      return { ok: false, error: 'failed' };
    }
  }
  if (permission === 'default') {
    notifyBrowserNotifyStateChanged();
    return { ok: false, error: 'dismissed' };
  }
  if (permission !== 'granted') {
    notifyBrowserNotifyStateChanged();
    return { ok: false, error: 'denied' };
  }
  try {
    const registration = await ensureServiceWorker();
    if (!registration) return { ok: false, error: 'unsupported' };
    await navigator.serviceWorker.ready;
    const key = await api.notifications.webPushKey();
    const applicationServerKey = urlBase64ToUint8Array(key.publicKey);
    let subscription = await registration.pushManager.getSubscription();
    if (!subscription) {
      subscription = await registration.pushManager.subscribe({ userVisibleOnly: true, applicationServerKey });
    }
    const json = subscription.toJSON();
    const endpoint = json.endpoint || subscription.endpoint;
    const p256dh = json.keys?.p256dh;
    const auth = json.keys?.auth;
    if (!endpoint || !p256dh || !auth) return { ok: false, error: 'incomplete' };
    const destination = await api.notifications.subscribeWebPush({
      clientId: browserClientId(),
      name: deviceLabel(),
      endpoint,
      keys: { p256dh, auth },
      enabled: true
    });
    setPushActiveFlag(true);
    restartBrowserNotificationWatcher();
    return { ok: true, destination };
  } catch (err) {
    notifyBrowserNotifyStateChanged();
    const detail = err instanceof Error ? err.message : '';
    return { ok: false, error: 'failed', detail };
  }
}

async function unsubscribeBrowserPush(): Promise<void> {
  if (!pushSupportedHere()) return;
  try {
    const registration = await navigator.serviceWorker.getRegistration('/');
    const subscription = registration ? await registration.pushManager.getSubscription() : null;
    if (subscription) await subscription.unsubscribe();
  } catch {
    // A failed unsubscribe still clears the local active flag below.
  }
}

export async function disableWebPush(destination?: Destination): Promise<void> {
  try {
    let mine = destination;
    if (!mine) {
      const list = await api.notifications.destinations();
      mine = (list.destinations || []).find((d) => d.kind === 'webpush' && d.clientId === browserClientId());
    }
    if (mine) {
      await api.notifications.updateDestination(mine.id, {
        name: mine.name,
        kind: 'webpush',
        enabled: false,
        privacyMax: mine.privacyMax,
        titleFormat: mine.titleFormat || ''
      });
    }
  } finally {
    await unsubscribeBrowserPush();
    setPushActiveFlag(false);
    restartBrowserNotificationWatcher();
  }
}

export async function cleanupBrowserPushForDeletedDestination(destination: Destination): Promise<void> {
  if (destination.kind !== 'webpush' || destination.clientId !== browserClientId()) return;
  await unsubscribeBrowserPush();
  setPushActiveFlag(false);
  restartBrowserNotificationWatcher();
}

export async function syncBrowserPushState(destinations: Destination[]): Promise<boolean> {
  const mine = destinations.find((d) => d.kind === 'webpush' && d.clientId === browserClientId());
  let hasSubscription = false;
  if (pushSupportedHere()) {
    try {
      const registration = await navigator.serviceWorker.getRegistration('/');
      const subscription = registration ? await registration.pushManager.getSubscription() : null;
      hasSubscription = Boolean(subscription);
    } catch {
      hasSubscription = false;
    }
  }
  const active = Boolean(mine && mine.enabled && hasSubscription);
  setPushActiveFlag(active);
  return active;
}

interface MailboxNotifySettings {
  enabled: boolean;
  disclosure: string;
  catchUpHours: number;
  expiresAt: number;
}

const settingsCache = new Map<string, MailboxNotifySettings>();

function valueFromSettings(resp: { snapshot?: { items?: Record<string, { value?: unknown }> }; definitions?: { key: string; value?: unknown }[] }, key: string): unknown {
  const item = resp.snapshot?.items?.[key];
  if (item && item.value !== undefined) return item.value;
  const def = resp.definitions?.find((d) => d.key === key);
  return def?.value;
}

async function mailboxNotifySettings(mailboxId: string): Promise<MailboxNotifySettings> {
  const cached = settingsCache.get(mailboxId);
  if (cached && cached.expiresAt > Date.now()) return cached;
  try {
    const resp = await api.settings.get(mailboxId);
    const enabled = Boolean(valueFromSettings(resp, 'notifications.enabled'));
    const disclosure = String(valueFromSettings(resp, 'notifications.disclosure') || 'generic');
    const catchUpHours = Number(valueFromSettings(resp, 'notifications.catchUpHours') || 24);
    const resolved = {
      enabled,
      disclosure: ['generic', 'mailbox', 'sender', 'subject'].includes(disclosure) ? disclosure : 'generic',
      catchUpHours: Number.isFinite(catchUpHours) && catchUpHours > 0 ? catchUpHours : 24,
      expiresAt: Date.now() + 60000
    };
    settingsCache.set(mailboxId, resolved);
    return resolved;
  } catch {
    return { enabled: false, disclosure: 'generic', catchUpHours: 24, expiresAt: Date.now() + 15000 };
  }
}

interface BrowserNotice {
  title: string;
  body: string;
}

function buildForegroundNotice(row: MessageRow, disclosure: string): BrowserNotice {
  const mailbox = row.mailboxName || row.mailboxEmail || '';
  const sender = row.fromName ? `${row.fromName} <${row.fromAddress}>` : row.fromAddress || '';
  const subject = row.subject || '';
  const generic = t('browserNotify.genericTitle');
  switch (disclosure) {
    case 'subject':
      return { title: subject || sender || mailbox || generic, body: [sender, mailbox].filter(Boolean).join(' · ') };
    case 'sender':
      return { title: sender || mailbox || generic, body: mailbox };
    case 'mailbox':
      return { title: mailbox || generic, body: '' };
    default:
      return { title: generic, body: '' };
  }
}

let watcherRunning = false;
let watcherTimer: ReturnType<typeof setTimeout> | null = null;
let pollInFlight = false;
let primed = false;
let waterline = 0;
const seenIds = new Set<string>();

function resetWatcherState(): void {
  primed = false;
  waterline = Date.now();
  seenIds.clear();
  settingsCache.clear();
}

async function pollForeground(): Promise<void> {
  if (!watcherRunning) return;
  if (!foregroundNotificationsActive() || pushActiveHere()) {
    primed = false;
    return;
  }
  if (pollInFlight) return;
  pollInFlight = true;
  try {
    const res = await api.messages.list({ limit: 20, folderRole: 'inbox' });
    if (!watcherRunning) return;
    const rows = res.messages || [];
    if (!primed) {
      for (const row of rows) seenIds.add(row.id);
      primed = true;
      return;
    }
    const fresh = rows.filter((row) => !seenIds.has(row.id));
    for (const row of rows) seenIds.add(row.id);
    if (seenIds.size > 1000) {
      const keep = new Set(rows.map((row) => row.id));
      for (const id of [...seenIds]) {
        if (!keep.has(id)) seenIds.delete(id);
      }
    }
    const incoming: MessageRow[] = [];
    for (const row of fresh) {
      if (!row.unread || row.junk || row.phishing) continue;
      const received = Date.parse(row.receivedAt);
      if (!Number.isFinite(received) || received < waterline - WATERLINE_SKEW_MS) continue;
      const notify = await mailboxNotifySettings(row.mailboxId);
      if (!notify.enabled) continue;
      if (Date.now() - received > notify.catchUpHours * 3600_000) continue;
      incoming.push(row);
    }
    if (!watcherRunning || !foregroundNotificationsActive() || pushActiveHere()) return;
    let shown = 0;
    for (const row of incoming) {
      if (shown >= MAX_INDIVIDUAL_NOTIFICATIONS) break;
      const notify = await mailboxNotifySettings(row.mailboxId);
      const notice = buildForegroundNotice(row, notify.disclosure);
      const url = `/?message=${encodeURIComponent(row.id)}`;
      const ok = await showNotification(notice.title, notice.body, url, `fg-${row.id}`);
      if (!ok) break;
      shown += 1;
    }
    const remaining = incoming.length - shown;
    if (shown > 0 && remaining > 0) {
      await showNotification(t('browserNotify.more', { count: remaining }), '', '/', `fg-more-${Date.now()}`);
    }
  } catch {
    // Polling failures are transient; the next interval retries.
  } finally {
    pollInFlight = false;
  }
}

function scheduleWatcher(delay: number): void {
  if (!watcherRunning) return;
  if (watcherTimer) clearTimeout(watcherTimer);
  watcherTimer = setTimeout(() => {
    watcherTimer = null;
    void pollForeground().finally(() => {
      if (watcherRunning) scheduleWatcher(POLL_MS);
    });
  }, delay);
}

const onWatcherFocus = () => {
  if (watcherRunning && !document.hidden) scheduleWatcher(0);
};
const onWatcherVisibility = () => {
  if (watcherRunning && !document.hidden) scheduleWatcher(0);
};

export function startBrowserNotificationWatcher(): void {
  if (typeof window === 'undefined' || watcherRunning) return;
  watcherRunning = true;
  resetWatcherState();
  void ensureServiceWorker();
  void syncBrowserPushStateFromServer();
  window.addEventListener('focus', onWatcherFocus);
  document.addEventListener('visibilitychange', onWatcherVisibility);
  scheduleWatcher(0);
}

async function syncBrowserPushStateFromServer(): Promise<void> {
  if (!pushSupportedHere()) {
    setPushActiveFlag(false);
    return;
  }
  try {
    const list = await api.notifications.destinations();
    await syncBrowserPushState(list.destinations || []);
  } catch {
    // Keep the last known flag; a later settings load will refresh it.
  }
}

export function stopBrowserNotificationWatcher(): void {
  watcherRunning = false;
  if (watcherTimer) clearTimeout(watcherTimer);
  watcherTimer = null;
  window.removeEventListener('focus', onWatcherFocus);
  document.removeEventListener('visibilitychange', onWatcherVisibility);
  resetWatcherState();
}

export function restartBrowserNotificationWatcher(): void {
  if (!watcherRunning) return;
  stopBrowserNotificationWatcher();
  startBrowserNotificationWatcher();
}
