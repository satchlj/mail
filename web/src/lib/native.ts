import { goto } from '$app/navigation';
import { Capacitor, registerPlugin, type PluginListenerHandle } from '@capacitor/core';
import { App } from '@capacitor/app';
import { Browser } from '@capacitor/browser';
import { PushNotifications } from '@capacitor/push-notifications';

import { api } from '#lib/api.ts';
import { mail } from '#lib/stores/mail.svelte.ts';
import { toast } from '#lib/toast.ts';
import { nativeAuth } from '#lib/native-auth.svelte.ts';

interface ExternalNavigationPlugin {
	open(options: { url: string }): Promise<void>;
}

const ExternalNavigation = registerPlugin<ExternalNavigationPlugin>('ExternalNavigation');

/** Translate Android ACTION_SENDTO mailto data into the existing composer URL. */
export function composePathFromMailto(value: string): string | null {
	let url: URL;
	try {
		url = new URL(value);
	} catch {
		return null;
	}
	if (url.protocol.toLowerCase() !== 'mailto:') return null;

	const params = new URLSearchParams();
	let pathRecipient = url.pathname || '';
	try {
		pathRecipient = decodeURIComponent(pathRecipient);
	} catch {
		return null;
	}
	pathRecipient = pathRecipient.trim();
	const recipients = [pathRecipient, ...url.searchParams.getAll('to')].filter(Boolean);
	if (recipients.length) params.set('to', recipients.join(', '));
	for (const field of ['cc', 'bcc', 'subject', 'body'] as const) {
		const values = url.searchParams.getAll(field).filter(Boolean);
		if (values.length) params.set(field, values.join(field === 'body' ? '\n' : ', '));
	}
	return `/compose${params.size ? `?${params.toString()}` : ''}`;
}

/**
 * Handle a link originating in email content. Web URLs leave the WebView via a
 * small Android plugin; mailto links stay in Unified Mail's shared composer.
 * Returns true synchronously when the caller should prevent normal navigation.
 */
export function openEmailLink(value: string): boolean {
	if (!Capacitor.isNativePlatform() || Capacitor.getPlatform() !== 'android') return false;
	const composePath = composePathFromMailto(value);
	if (composePath) {
		void goto(composePath);
		return true;
	}

	let protocol = '';
	try {
		protocol = new URL(value).protocol.toLowerCase();
	} catch {
		return false;
	}
	if (!['http:', 'https:', 'geo:'].includes(protocol)) return false;
	void ExternalNavigation.open({ url: value }).catch((error) => {
		console.warn('could not open external email link', error);
		toast.error('Could not open link');
	});
	return true;
}

async function openExternalUrl(value: string, onAuthenticated?: () => Promise<void>): Promise<boolean> {
	if (await nativeAuth.handleCallback(value)) {
		if (nativeAuth.ready) await onAuthenticated?.();
		return true;
	}
	const composePath = composePathFromMailto(value);
	if (!composePath) return false;
	void goto(composePath);
	return true;
}

/**
 * Let an open overlay (a bottom sheet, a dialog) take Android's back button
 * or gesture: while the returned remover hasn't been called, back runs
 * `onBack` instead of navigating. Capacitor only falls back to WebView history
 * when no `backButton` listener exists, so removing ours restores that. A
 * no-op on the web/PWA, where Escape closes overlays.
 */
export function interceptAndroidBack(onBack: () => void): () => void {
	if (!Capacitor.isNativePlatform() || Capacitor.getPlatform() !== 'android') return () => {};
	let removed = false;
	let handle: PluginListenerHandle | null = null;
	void App.addListener('backButton', () => onBack()).then((h) => {
		if (removed) void h.remove();
		else handle = h;
	});
	return () => {
		removed = true;
		void handle?.remove();
	};
}

function openNotification(data: Record<string, unknown> | undefined): void {
	const threadId = typeof data?.thread_id === 'string' ? data.thread_id : null;
	if (threadId) void goto(`/thread/${encodeURIComponent(threadId)}`);
	else void goto('/');
}

let lastPushToken: string | null = null;
let registeredPushOrigin: string | null = null;

/**
 * Ensure the Android device's FCM token is registered with the currently
 * active server origin. Safe to call after signing in or switching servers.
 */
export async function syncNativePushRegistration(): Promise<void> {
	if (!Capacitor.isNativePlatform() || Capacitor.getPlatform() !== 'android') return;
	if (!nativeAuth.ready) return;
	const origin = nativeAuth.apiOrigin;
	if (registeredPushOrigin === origin) return;
	registeredPushOrigin = origin;

	if (lastPushToken) {
		void api.registerPushDevice(lastPushToken).catch((error) => {
			if (registeredPushOrigin === origin) registeredPushOrigin = null;
			console.warn('push token registration failed', error);
		});
		return;
	}
	await PushNotifications.createChannel({
		id: 'mail',
		name: 'New mail',
		description: 'Notifications for newly received messages',
		importance: 4,
		visibility: 0,
		vibration: true
	});
	let permission = await PushNotifications.checkPermissions();
	if (permission.receive === 'prompt' || permission.receive === 'prompt-with-rationale') {
		permission = await PushNotifications.requestPermissions();
	}
	if (permission.receive === 'granted') await PushNotifications.register();
}

export function resetNativePushRegistration(): void {
	registeredPushOrigin = null;
}

/**
 * Install the very small native bridge. On the web/PWA this is a no-op, so all
 * UI remains shared and native-only dependencies never alter browser behavior.
 */
export async function startNativeBridge(): Promise<() => void> {
	if (!Capacitor.isNativePlatform() || Capacitor.getPlatform() !== 'android') return () => {};
	const handleDocumentLink = (event: MouseEvent) => {
		const target = event.target;
		if (!(target instanceof Element)) return;
		const link = target.closest<HTMLAnchorElement>('a[href]');
		if (!link || !openEmailLink(link.href)) return;
		event.preventDefault();
		event.stopPropagation();
	};
	document.addEventListener('click', handleDocumentLink, true);
	const startPush = () => syncNativePushRegistration();

	// Restoring the session only reads secure storage; run it alongside the
	// listener setup rather than after it.
	const restored = nativeAuth.initialize();
	const handles = await Promise.all([
		App.addListener('appUrlOpen', ({ url }) => void openExternalUrl(url, startPush)),
		Browser.addListener('browserFinished', () => nativeAuth.browserClosed()),
		PushNotifications.addListener('registration', ({ value }) => {
			lastPushToken = value;
			if (!nativeAuth.ready) return;
			const origin = nativeAuth.apiOrigin;
			registeredPushOrigin = origin;
			void api.registerPushDevice(value).catch((error) => {
				if (registeredPushOrigin === origin) registeredPushOrigin = null;
				console.warn('push token registration failed', error);
			});
		}),
		PushNotifications.addListener('registrationError', ({ error }) => {
			console.error('native push registration failed', error);
			toast.error('Notifications could not be enabled.');
		}),
		PushNotifications.addListener('pushNotificationReceived', () => {
			void mail.refresh({ silent: true });
			void mail.refreshUnreadCounts();
		}),
		PushNotifications.addListener('pushNotificationActionPerformed', ({ notification }) => {
			openNotification(notification.data as Record<string, unknown> | undefined);
		})
	]);

	const launch = await App.getLaunchUrl();
	await restored;
	if (launch?.url) await openExternalUrl(launch.url, startPush);
	if (nativeAuth.ready) await startPush();

	return () => {
		document.removeEventListener('click', handleDocumentLink, true);
		for (const handle of handles) void handle.remove();
	};
}
