import { expect, type Page, type APIRequestContext } from '@playwright/test';

/**
 * Attach a uniform uncaught-error collector to a page. Any `pageerror`
 * (uncaught exception in page context) is recorded; call the returned
 * assertNoErrors() to fail the test if any fired. This is the whole reason
 * the suite exists: the mobile-drawer regression was an uncaught
 * `Context "Tooltip.Provider" not found` thrown on click, invisible to a
 * plain "is it visible" check.
 */
export function collectPageErrors(page: Page) {
	const errors: string[] = [];
	page.on('pageerror', (e) => errors.push(e.message));
	return {
		errors,
		assertNoErrors(context = 'page') {
			expect(errors, `uncaught page errors on ${context}:\n${errors.join('\n')}`).toEqual([]);
		}
	};
}

/** The access token a mocked refresh at the sign-in server hands out. */
export const REFRESHED_TOKEN = 'refreshed-test-token';

/**
 * Make a Playwright page boot through the Android-only startup path without an
 * emulator. The native plugin surface is deliberately minimal; secure storage
 * returns a valid restored bearer session after the requested delay. The app
 * makes its HTTP requests with the WebView's fetch, so the sign-in server is
 * mocked with page.route: a refresh answers with REFRESHED_TOKEN.
 */
export async function installMockAndroidRuntime(
	page: Page,
	options: {
		secureStorageDelay?: number;
		noSavedSession?: boolean;
		tokenExpiresAt?: number;
		/** The sign-in server can't be reached. */
		failAuthServer?: boolean;
		/** The sign-in server answers a token refresh after this many ms. */
		authDelay?: number;
		/** Saved tokens predate the RFC 8707 resource grant. */
		legacyGrant?: boolean;
		/** Share.share rejects the way dismissing Android's share sheet does. */
		shareCancels?: boolean;
	} = {}
): Promise<void> {
	await page.route('https://auth.example.com/**', async (route) => {
		if (options.failAuthServer) return route.abort('connectionrefused');
		await new Promise((resolve) => setTimeout(resolve, options.authDelay ?? 0));
		if (new URL(route.request().url()).pathname !== '/api/oidc/token') {
			return route.fulfill({ status: 404, json: { error: 'not_found' } });
		}
		return route.fulfill({
			headers: { 'access-control-allow-origin': '*' },
			json: { access_token: REFRESHED_TOKEN, token_type: 'bearer', expires_in: 43200 }
		});
	});
	await page.addInitScript(
		({ secureStorageDelay, tokenExpiresAt, legacyGrant, shareCancels, noSavedSession }) => {
			const method = (name: string) => ({ name, rtype: 'promise' });
			const plugin = (name: string, methods: string[]) => ({
				name,
				methods: methods.map(method)
			});
			const token = JSON.stringify({
				accessToken: 'restored-test-token',
				refreshToken: 'restored-test-refresh-token',
				expiresAt: tokenExpiresAt ?? Date.now() + 3_600_000,
				...(legacyGrant ? {} : { resource: 'https://mail.example.com/' })
			});
			const calls: Array<{
				pluginName: string;
				methodName: string;
				options: Record<string, unknown> | undefined;
			}> = [];

			Object.assign(window, { androidBridge: {}, __nativeCalls: calls });
			const pluginHeaders = [
				plugin('SecureStorage', ['get', 'set', 'remove']),
				plugin('ExternalNavigation', ['open']),
				plugin('App', ['addListener', 'removeListener', 'getLaunchUrl']),
				plugin('Browser', ['addListener', 'removeListener', 'open', 'close']),
				plugin('PushNotifications', [
					'addListener',
					'removeListener',
					'createChannel',
					'checkPermissions',
					'requestPermissions',
					'register'
				]),
				plugin('CapacitorCookies', ['setCookie', 'deleteCookie']),
				plugin('Filesystem', ['readdir', 'rmdir', 'writeFile']),
				plugin('Share', ['canShare', 'share'])
			];
			(window as unknown as { Capacitor: Record<string, unknown> }).Capacitor = {
				PluginHeaders: pluginHeaders,
				nativePromise: async (
					pluginName: string,
					methodName: string,
					options?: Record<string, unknown>
				) => {
					calls.push({ pluginName, methodName, options });
					if (pluginName === 'SecureStorage' && methodName === 'get') {
						await new Promise((resolve) => setTimeout(resolve, secureStorageDelay));
						return { value: noSavedSession ? null : token };
					}
					if (pluginName === 'Filesystem') {
						if (methodName === 'readdir') {
							return { files: [{ name: '1000', type: 'directory', size: 0, mtime: 1000, uri: '' }] };
						}
						if (methodName === 'writeFile') {
							return { uri: `file:///data/user/0/app/cache/${String(options?.path)}` };
						}
						return {};
					}
					if (pluginName === 'Share' && methodName === 'share') {
						if (shareCancels) throw new Error('Share canceled');
						return { activityType: '' };
					}
					if (methodName === 'addListener') return `${pluginName}-listener`;
					if (pluginName === 'App' && methodName === 'getLaunchUrl') return {};
					if (pluginName === 'PushNotifications' && methodName === 'checkPermissions') {
						return { receive: 'denied' };
					}
					return {};
				}
			};
		},
		{
			secureStorageDelay: options.secureStorageDelay ?? 0,
			tokenExpiresAt: options.tokenExpiresAt,
			legacyGrant: options.legacyGrant ?? false,
			noSavedSession: options.noSavedSession ?? false,
			shareCancels: options.shareCancels ?? false
		}
	);
}

/** Grab the newest thread id from the read-only /api/search endpoint. */
export async function firstThreadId(request: APIRequestContext): Promise<string> {
	const res = await request.get('/api/search?q=*&limit=1');
	expect(res.ok(), `/api/search failed: ${res.status()}`).toBeTruthy();
	const rows = (await res.json()) as Array<{ thread: string }>;
	expect(rows.length, 'notmuch store returned no threads').toBeGreaterThan(0);
	return rows[0].thread;
}

export interface ThreadSummaryRow {
	thread: string;
	tags: string[];
	in_inbox?: boolean;
}

/** The unified inbox preset (raw notmuch query) from read-only /api/queries. */
export async function inboxPreset(request: APIRequestContext): Promise<string> {
	const res = await request.get('/api/queries');
	expect(res.ok(), `/api/queries failed: ${res.status()}`).toBeTruthy();
	const presets = (await res.json()) as { unified: Record<string, string> };
	return presets.unified.inbox;
}

/** Account tag → kind, from read-only /api/config. */
export async function accountKinds(
	request: APIRequestContext
): Promise<Record<string, 'lieer' | 'mbsync'>> {
	const res = await request.get('/api/config');
	expect(res.ok(), `/api/config failed: ${res.status()}`).toBeTruthy();
	const cfg = (await res.json()) as {
		accounts: Array<{ tag: string; kind: 'lieer' | 'mbsync' }>;
	};
	return Object.fromEntries(cfg.accounts.map((a) => [a.tag, a.kind]));
}

/** Read-only /api/search for a raw query; returns the summary rows. */
export async function searchThreads(
	request: APIRequestContext,
	query: string,
	limit = 200
): Promise<ThreadSummaryRow[]> {
	const res = await request.get(`/api/search?q=${encodeURIComponent(query)}&limit=${limit}`);
	expect(res.ok(), `/api/search failed: ${res.status()}`).toBeTruthy();
	return (await res.json()) as ThreadSummaryRow[];
}
