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
