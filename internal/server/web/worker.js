// The admin panel's helper in the browser: shows alerts, also when the panel is closed. It keeps nothing and leaves the
// page's own requests alone.
"use strict";
addEventListener("install", () => skipWaiting());
addEventListener("activate", e => e.waitUntil(clients.claim()));

addEventListener("push", e => {
  let m = {};
  try { m = e.data.json(); } catch { /* then there's only the name */ }
  e.waitUntil(registration.showNotification(m.title || "Homeport", { body: m.text || "The admin panel says more.", icon: "/assets/homeport-192.png", tag: m.tag, renotify: !!m.tag }));
});

addEventListener("notificationclick", e => {
  e.notification.close();
  e.waitUntil((async () => {
    const [page] = (await clients.matchAll({ type: "window" })).filter(c => new URL(c.url).pathname === "/admin");
    if (!page) return clients.openWindow("/admin#alerts");
    page.postMessage({ go: "#alerts" });
    return page.focus();
  })());
});
