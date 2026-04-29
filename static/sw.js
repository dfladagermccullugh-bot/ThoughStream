// ThoughStream service worker — shell cache + network-first for HTML.
const VERSION = 'ts-v1';
const SHELL = ['/icon.svg', '/manifest.webmanifest'];

self.addEventListener('install', (e) => {
  e.waitUntil(caches.open(VERSION).then(c => c.addAll(SHELL)).then(() => self.skipWaiting()));
});

self.addEventListener('activate', (e) => {
  e.waitUntil(
    caches.keys().then(keys =>
      Promise.all(keys.filter(k => k !== VERSION).map(k => caches.delete(k)))
    ).then(() => self.clients.claim())
  );
});

self.addEventListener('fetch', (event) => {
  const req = event.request;
  if (req.method !== 'GET') return;
  const url = new URL(req.url);

  // Never cache the API.
  if (url.pathname.startsWith('/api/')) return;

  // Network-first for the room HTML; fall back to last-good copy.
  if (url.pathname === '/' || url.pathname.startsWith('/r/')) {
    event.respondWith(
      fetch(req).then(res => {
        const copy = res.clone();
        caches.open(VERSION).then(c => c.put('/__shell', copy));
        return res;
      }).catch(() => caches.match('/__shell').then(r => r || new Response('offline', { status: 503 })))
    );
    return;
  }

  // Cache-first for static assets.
  event.respondWith(
    caches.match(req).then(hit => hit || fetch(req).then(res => {
      if (res.ok) {
        const copy = res.clone();
        caches.open(VERSION).then(c => c.put(req, copy));
      }
      return res;
    }))
  );
});
