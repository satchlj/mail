import { test, expect, type Page, type Route } from '@playwright/test';
import { collectPageErrors, installMockAndroidRuntime } from './helpers';

// The front door (deploy/mail-upstream-errors.conf) answers with a JSON `code`
// when it can't reach the mail host. The app must say so instead of spinning, and clear
// the message by itself once the server answers again.

type Mode = 'ok' | 'host-unreachable' | 'network-down' | 'sync-busy';

async function mockApi(page: Page, getMode: () => Mode) {
	await page.route('**/api/**', async (route: Route) => {
		const url = new URL(route.request().url());
		const mode = getMode();
		if (mode === 'network-down') return route.abort('connectionrefused');
		if (mode === 'host-unreachable') {
			return route.fulfill({
				status: 502,
				headers: { 'x-unified-mail-error': 'mail-host-unreachable' },
				json: { code: 'mail-host-unreachable', detail: 'front door says no' }
			});
		}
		if (mode === 'sync-busy' && url.pathname === '/api/search') {
			return route.fulfill({ status: 503, json: { detail: 'mail sync is still running' } });
		}
		let body: unknown = {};
		switch (url.pathname) {
			case '/api/config':
				body = {
					instance: 'test',
					accounts: [
						{ name: 'personal', tag: 'personal', kind: 'lieer', label: 'Personal', short_label: 'P', address: 'me@example.com' }
					]
				};
				break;
			case '/api/settings': body = { accounts: [], default_from: 'personal' }; break;
			case '/api/queries':
				body = { unified: { inbox: 'tag:inbox', drafts: 'tag:draft' }, accounts: {} };
				break;
			case '/api/health':
				body = { now: Math.floor(Date.now() / 1000), db: { revision: 1 }, counts: { inbox: 0 }, accounts: {} };
				break;
			case '/api/revision': body = { revision: 1 }; break;
			case '/api/count': body = { count: 0 }; break;
			case '/api/search': body = []; break;
		}
		await route.fulfill({ json: body });
	});
}

const status = (page: Page) => page.locator('header button[aria-haspopup="dialog"]').last();

test('says the mail host is unreachable, then recovers on its own', async ({ page }) => {
	const errors = collectPageErrors(page);
	await page.clock.install();
	let mode: Mode = 'host-unreachable';
	await mockApi(page, () => mode);
	await page.goto('/');

	await expect(page.getByText("Couldn't load mail")).toBeVisible();
	await expect(page.getByText(/Can't reach the mail host\. .*proxy can't connect/)).toBeVisible();
	await expect(page.getByRole('button', { name: "Can't reach the mail host" })).toBeVisible();

	await page.getByRole('button', { name: "Can't reach the mail host" }).click();
	await expect(page.getByTestId('connection-problem')).toContainText("proxy can't connect to the mail host");
	await page.keyboard.press('Escape');

	mode = 'ok';
	await page.clock.fastForward(10_000);
	await expect(page.getByRole('button', { name: "Can't reach the mail host" })).toHaveCount(0);
	await expect(page.getByText("No mail — you're clear")).toBeVisible();
	errors.assertNoErrors('connection recovery');
});

test('a request that never gets an answer says the server is unreachable', async ({ page }) => {
	const errors = collectPageErrors(page);
	let mode: Mode = 'network-down';
	await mockApi(page, () => mode);
	await page.goto('/');
	await expect(page.getByRole('button', { name: "Can't reach the mail server" })).toBeVisible();
	await expect(page.getByText(/No answer from /)).toBeVisible();
	errors.assertNoErrors('network down');
});

test("the API's own errors are not reported as connection problems", async ({ page }) => {
	const errors = collectPageErrors(page);
	await mockApi(page, () => 'sync-busy');
	await page.goto('/');
	await expect(page.getByText('mail sync is still running')).toBeVisible();
	await expect(page.getByTestId('connection-problem')).toHaveCount(0);
	await expect(page.getByRole('button', { name: /Can't reach/ })).toHaveCount(0);
	errors.assertNoErrors('api error');
});

test('Android reads mail with the WebView fetch and its bearer token', async ({ page }) => {
	const errors = collectPageErrors(page);
	// Not Capacitor's native HTTP plugin: Android's HttpURLConnection stalls on
	// networks with broken IPv6, where the WebView falls back to IPv4 at once.
	await installMockAndroidRuntime(page);
	await mockApi(page, () => 'ok');
	const authorizations: string[] = [];
	page.on('request', (request) => {
		if (new URL(request.url()).pathname.startsWith('/api/')) {
			authorizations.push(request.headers()['authorization'] ?? '');
		}
	});
	await page.goto('/');
	await expect(page.getByText("No mail — you're clear")).toBeVisible();
	await expect(page.getByRole('button', { name: /Can't reach/ })).toHaveCount(0);
	expect(authorizations.length).toBeGreaterThan(0);
	expect(new Set(authorizations)).toEqual(new Set(['Bearer restored-test-token']));
	errors.assertNoErrors('android fetch');
});

test('Android says so when the sign-in server is unreachable, and keeps the session', async ({ page }) => {
	const errors = collectPageErrors(page);
	await installMockAndroidRuntime(page, { tokenExpiresAt: Date.now() - 1_000, failAuthServer: true });
	await mockApi(page, () => 'ok');
	await page.goto('/');
	// The app opens instead of waiting on a startup screen.
	await expect(page.getByRole('heading', { name: 'Inbox' })).toBeVisible();
	await expect(page.getByRole('button', { name: 'Sign-in service not responding' })).toBeVisible();
	const calls = await page.evaluate(
		() =>
			(window as unknown as { __nativeCalls: Array<{ pluginName: string; methodName: string }> })
				.__nativeCalls
	);
	expect(calls).not.toContainEqual(expect.objectContaining({ pluginName: 'SecureStorage', methodName: 'remove' }));
	expect(calls).not.toContainEqual(expect.objectContaining({ pluginName: 'Browser', methodName: 'open' }));
	errors.assertNoErrors('android auth unreachable');
});
