// Unsubscribe flow shared by the message-header affordance and the block
// dialog's "Unsubscribe instead". Unsubscribing is independent of blocking.
//
// one_click / mailto: the SERVER performs it (it re-reads the message's own
// headers; the client never sends a URL). http-only: the user has to visit the
// sender's page, which opens outside the app.

import { SvelteSet } from 'svelte/reactivity';
import { api, ApiError } from '#lib/api.ts';
import { openEmailLink } from '#lib/native.ts';
import { toast } from '#lib/toast.ts';
import type { Message, Unsubscribe } from '#lib/types.ts';

/** Message ids unsubscribed this session (drives the "Unsubscribed" state). */
export const unsubscribed = new SvelteSet<string>();

/** The server can unsubscribe without the user visiting a web page. */
export function serverSideUnsubscribe(u: Unsubscribe | null | undefined): boolean {
	return !!u && (u.one_click || !!u.mailto);
}

/** The bare address of a `mailto:` URI, for confirmation copy. */
export function mailtoAddress(uri: string | null): string {
	if (!uri) return '';
	try {
		return decodeURIComponent(new URL(uri).pathname);
	} catch {
		return uri.replace(/^mailto:/i, '').split('?')[0];
	}
}

/**
 * Open a web URL outside the app: Android hands it to the system browser via
 * the ExternalNavigation plugin (the WebView has no popup windows); the web
 * build opens a new tab.
 */
export function openExternal(url: string): void {
	if (openEmailLink(url)) return;
	window.open(url, '_blank', 'noopener,noreferrer');
}

/**
 * Ask the server to unsubscribe from `message`'s list. Resolves true on
 * success; failures surface a toast (with an "Open link" fallback when the
 * message also advertises a web page) and resolve false.
 */
export async function performUnsubscribe(message: Message): Promise<boolean> {
	try {
		await api.unsubscribe(message.id);
		unsubscribed.add(message.id);
		return true;
	} catch (e) {
		const http = message.unsubscribe?.http ?? null;
		toast.error('Unsubscribe failed', {
			description: e instanceof ApiError ? e.detail : 'Please try again.',
			...(http ? { action: { label: 'Open link', onClick: () => openExternal(http) } } : {})
		});
		return false;
	}
}
