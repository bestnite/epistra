// Browser notification helpers: Web Push subscriptions registered as
// notification destinations.
import { api, type Destination } from '$lib/api';

const CLIENT_ID_KEY = 'mail.browserNotify.clientId';
const PUSH_ACTIVE_KEY = 'mail.browserNotify.pushActive';
export const BROWSER_NOTIFY_STATE_EVENT = 'mail:browser-notify-state';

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
  }
}

export async function cleanupBrowserPushForDeletedDestination(destination: Destination): Promise<void> {
  if (destination.kind !== 'webpush' || destination.clientId !== browserClientId()) return;
  await unsubscribeBrowserPush();
  setPushActiveFlag(false);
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
