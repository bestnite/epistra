// Service worker for Web Push delivery and notification clicks.
// It never caches app responses; its only job is to show a notification and
// route a click to a same-origin Mail URL.

self.addEventListener('install', () => {
  self.skipWaiting();
});

self.addEventListener('activate', (event) => {
  event.waitUntil(self.clients.claim());
});

function safeLocalUrl(raw) {
  try {
    const url = new URL(typeof raw === 'string' && raw ? raw : '/', self.location.origin);
    if (url.origin !== self.location.origin) return '/';
    return url.pathname + url.search + url.hash;
  } catch {
    return '/';
  }
}

self.addEventListener('push', (event) => {
  let data = {};
  try {
    data = event.data ? event.data.json() : {};
  } catch {
    data = {};
  }
  if (!data || typeof data !== 'object') data = {};
  const title = typeof data.title === 'string' && data.title ? data.title : 'New mail';
  const options = {
    body: typeof data.body === 'string' ? data.body : '',
    icon: '/icon-192.png',
    badge: '/icon-192.png',
    tag: typeof data.tag === 'string' && data.tag ? data.tag : undefined,
    data: { url: safeLocalUrl(data.url) }
  };
  event.waitUntil(self.registration.showNotification(title, options));
});

self.addEventListener('notificationclick', (event) => {
  event.notification.close();
  const data = event.notification.data || {};
  const target = safeLocalUrl(data.url);
  event.waitUntil((async () => {
    const clientList = await self.clients.matchAll({ type: 'window', includeUncontrolled: true });
    for (const client of clientList) {
      try {
        const current = new URL(client.url);
        if (current.origin !== self.location.origin) continue;
        if ('focus' in client) await client.focus();
        if (current.pathname + current.search + current.hash !== target) {
          if ('navigate' in client) {
            try {
              await client.navigate(target);
              return;
            } catch {
              // Fall through to opening a window.
            }
          }
          if (self.clients.openWindow) {
            await self.clients.openWindow(target);
            return;
          }
        }
        return;
      } catch {
        // Try the next client or open a new window.
      }
    }
    if (self.clients.openWindow) await self.clients.openWindow(target);
  })());
});
