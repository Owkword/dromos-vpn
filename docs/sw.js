// Dromos VPN Offline-First Service Worker (v6)
// Network-first with cache: "no-store" so online updates appear immediately on first reopen,
// with instant offline cache fallback when github.io is blocked (e.g., school Wi-Fi) or offline.
const CACHE_NAME = "dromos-vpn-offline-v13";
const PRECACHE_URLS = [
  "./",
  "./index.html",
  "./assets/logo.png",
  "./assets/selawk.ttf",
  "./assets/selawksb.ttf",
  "./assets/selawkb.ttf"
];

self.addEventListener("install", (event) => {
  event.waitUntil(
    caches.open(CACHE_NAME)
      .then((cache) => cache.addAll(PRECACHE_URLS))
      .then(() => self.skipWaiting())
  );
});

self.addEventListener("activate", (event) => {
  event.waitUntil(
    caches.keys().then((keys) =>
      Promise.all(keys.filter((k) => k !== CACHE_NAME).map((k) => caches.delete(k)))
    ).then(() => self.clients.claim())
  );
});

self.addEventListener("fetch", (event) => {
  const req = event.request;
  if (req.method !== "GET") return;
  const url = new URL(req.url);
  if (url.origin !== self.location.origin) return;

  event.respondWith(
    fetch(req, { cache: "no-store" })
      .then((resp) => {
        if (resp && resp.ok) {
          const copy = resp.clone();
          caches.open(CACHE_NAME).then((c) => c.put(req, copy)).catch(() => {});
        }
        return resp;
      })
      .catch(() => caches.match(req).then((hit) => hit || caches.match("./index.html")))
  );
});
