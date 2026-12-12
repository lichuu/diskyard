// diskyard service worker: shows Web Push alerts and focuses the console when
// a notification is clicked. The server sends JSON {title, body, tag, url};
// anything else is shown as plain text.

const DEFAULT_TITLE = 'diskyard';

self.addEventListener('install', () => {
  self.skipWaiting();
});

self.addEventListener('activate', (event) => {
  event.waitUntil(self.clients.claim());
});

function parsePush(data) {
  if (!data) return { title: DEFAULT_TITLE, body: '' };
  let text = '';
  try {
    text = data.text();
  } catch {
    return { title: DEFAULT_TITLE, body: '' };
  }
  try {
    const msg = JSON.parse(text);
    if (msg && typeof msg === 'object') {
      return {
        title: typeof msg.title === 'string' && msg.title ? msg.title : DEFAULT_TITLE,
        body: typeof msg.body === 'string' ? msg.body : '',
        tag: typeof msg.tag === 'string' && msg.tag ? msg.tag : undefined,
        url: typeof msg.url === 'string' ? msg.url : '/',
        level: typeof msg.level === 'string' ? msg.level : undefined,
      };
    }
  } catch {
    // Not JSON: fall through to plain text.
  }
  return { title: DEFAULT_TITLE, body: text };
}

// Only ever navigate within the console's own origin.
function sameOriginUrl(raw) {
  try {
    const u = new URL(raw || '/', self.location.origin);
    return u.origin === self.location.origin ? u.href : self.location.origin + '/';
  } catch {
    return self.location.origin + '/';
  }
}

self.addEventListener('push', (event) => {
  const msg = parsePush(event.data);
  const options = {
    body: msg.body,
    data: { url: sameOriginUrl(msg.url) },
    requireInteraction: msg.level === 'critical',
  };
  if (msg.tag) {
    options.tag = msg.tag;
    options.renotify = true;
  }
  event.waitUntil(self.registration.showNotification(msg.title, options));
});

self.addEventListener('notificationclick', (event) => {
  event.notification.close();
  const target = sameOriginUrl(event.notification.data && event.notification.data.url);
  event.waitUntil(
    (async () => {
      const windows = await self.clients.matchAll({ type: 'window', includeUncontrolled: true });
      for (const client of windows) {
        if (new URL(client.url).origin !== self.location.origin) continue;
        if ('focus' in client) {
          const focused = await client.focus();
          if (client.url !== target && 'navigate' in focused) {
            try {
              await focused.navigate(target);
            } catch {
              // Navigation of uncontrolled clients can be refused; focus is enough.
            }
          }
          return;
        }
      }
      if (self.clients.openWindow) await self.clients.openWindow(target);
    })(),
  );
});
