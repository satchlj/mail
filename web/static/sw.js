// Unified Mail service worker — passthrough fetch (NO caching) + Web Push.
//
// It exists so the app is installable as a PWA and can receive VAPID Web Push
// notifications on Android, iOS (Home Screen PWA), and desktop browsers.
// Every fetch still goes straight to the network.

self.addEventListener('install', () => {
	self.skipWaiting();
});

self.addEventListener('activate', (event) => {
	event.waitUntil(self.clients.claim());
});

self.addEventListener('fetch', () => {
	// Passthrough: do not call event.respondWith, so the browser performs the
	// default network fetch unchanged.
});

self.addEventListener('push', (event) => {
	let data = {};
	if (event.data) {
		try {
			data = event.data.json();
		} catch {
			data = { body: event.data.text() };
		}
	}
	const title = data.title || 'New mail';
	const body = data.body || '';
	const threadId = data.thread_id || '';
	const options = {
		body,
		icon: '/icons/icon-192.png?v=correspondence-1',
		badge: '/icons/icon-monochrome-192.png?v=correspondence-1',
		tag: threadId ? `thread-${threadId}` : 'unified-mail',
		data: { url: threadId ? `/thread/${encodeURIComponent(threadId)}` : '/' }
	};
	event.waitUntil(self.registration.showNotification(title, options));
});

self.addEventListener('notificationclick', (event) => {
	event.notification.close();
	const targetUrl = (event.notification.data && event.notification.data.url) || '/';
	event.waitUntil(
		self.clients.matchAll({ type: 'window', includeUncontrolled: true }).then((clients) => {
			for (const client of clients) {
				if ('focus' in client) {
					if ('navigate' in client) {
						return client.navigate(targetUrl).then(() => client.focus());
					}
					return client.focus();
				}
			}
			if (self.clients.openWindow) {
				return self.clients.openWindow(targetUrl);
			}
		})
	);
});
