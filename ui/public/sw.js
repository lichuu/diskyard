// Service worker for the installed app. It keeps a copy of the page shell so
// the app opens, and says the server cannot be reached, when it is offline.
// It never answers for the API: what the shares are always comes from the
// server, and nothing a signed-in session fetched is ever stored.
const CACHE = 'diskyard-shell-2';
const SHELL = ['./', 'app.css', 'app.js', 'theme.js', 'favicon.svg', 'manifest.json', 'fonts/SchibstedGrotesk.woff2', 'icons/icon-192.png'];
const API = new URL('api/', self.registration.scope).pathname;

self.addEventListener('install', (e) => {
  e.waitUntil(caches.open(CACHE).then((c) => c.addAll(SHELL)).then(() => self.skipWaiting()));
});

self.addEventListener('activate', (e) => {
  e.waitUntil(caches.keys()
    .then((keys) => Promise.all(keys.filter((k) => k !== CACHE).map((k) => caches.delete(k))))
    .then(() => self.clients.claim()));
});

self.addEventListener('fetch', (e) => {
  const url = new URL(e.request.url);
  if (e.request.method !== 'GET' || url.origin !== self.location.origin || url.pathname.startsWith(API)) return;
  // The server first, so a new version of diskyard is never hidden behind an
  // old copy; the stored copy only when the server does not answer.
  e.respondWith(fetch(e.request).then((res) => {
    if (res.ok) {
      const copy = res.clone();
      e.waitUntil(caches.open(CACHE).then((c) => c.put(e.request, copy)));
    }
    return res;
  }).catch(() => caches.match(e.request).then((hit) => hit || Response.error())));
});

// A notification sent by the server (an alert): show it. The message is
// {"title", "body", "tag", "url"}; anything unreadable still shows something,
// because a push that shows nothing loses the permission on some phones.
self.addEventListener('push', (e) => {
  let m = {};
  try { m = e.data ? e.data.json() : {}; } catch { m = { body: e.data ? e.data.text() : '' }; }
  const title = typeof m.title === 'string' && m.title ? m.title : 'diskyard';
  e.waitUntil(self.registration.showNotification(title, {
    body: typeof m.body === 'string' ? m.body : '',
    tag: typeof m.tag === 'string' ? m.tag : undefined,
    // A newer alert takes the older one's place, and still makes a sound.
    renotify: typeof m.tag === 'string' && !!m.tag,
    icon: 'icons/icon-192.png',
    badge: 'icons/badge-96.png',
    data: { url: typeof m.url === 'string' && m.url.startsWith('#/') ? m.url : '#/alerts' },
  }));
});

// Pressing it opens the app at the place it is about, in the window that is
// already open if there is one.
self.addEventListener('notificationclick', (e) => {
  e.notification.close();
  const target = new URL(e.notification.data?.url || '#/alerts', self.registration.scope).href;
  e.waitUntil(self.clients.matchAll({ type: 'window', includeUncontrolled: true }).then((wins) => {
    const win = wins.find((w) => w.url.startsWith(self.registration.scope));
    if (win) return win.navigate(target).then((w) => (w || win).focus()).catch(() => win.focus());
    return self.clients.openWindow(target);
  }));
});
