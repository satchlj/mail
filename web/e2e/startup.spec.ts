import { test, expect } from '@playwright/test';
import { installMockAndroidRuntime, collectPageErrors } from './helpers';

for (const { unavailable, search } of [
	{ unavailable: false, search: false },
	{ unavailable: true, search: false },
	{ unavailable: false, search: true }
]) {
	test(`Android startup ${unavailable ? 'recovers after unavailable presets' : search ? 'preserves account scope and search totals' : 'loads the inbox once without redundant counts'}`, async ({ page }) => {
		const errors = collectPageErrors(page);
		await installMockAndroidRuntime(page);
		await page.clock.install();
		let failPresets = unavailable;
		const requests: Array<{ path: string; query: string }> = [];
		await page.route('**/api/**', async route => {
			const url = new URL(route.request().url());
			requests.push({ path: url.pathname, query: url.searchParams.get('q') ?? '' });
			let body: unknown = {};
			switch (url.pathname) {
				case '/api/config':
					await new Promise(resolve => setTimeout(resolve, 250));
					body = { instance: 'test', accounts: [{ name: 'personal', tag: 'personal', kind: 'lieer', label: 'Personal', short_label: 'P', address: 'me@example.com' }] };
					break;
				case '/api/settings': body = { accounts: [], default_from: 'personal' }; break;
				case '/api/queries':
					await new Promise(resolve => setTimeout(resolve, 150));
					if (failPresets) return route.fulfill({ status: 503, json: { detail: 'Temporary failure' } });
					body = { unified: { inbox: 'tag:personal and tag:inbox', drafts: 'tag:personal and tag:draft' }, accounts: {} };
					break;
				case '/api/health':
					await new Promise(resolve => setTimeout(resolve, 400));
					body = { db: { revision: 1 }, accounts: {} }; break;
				case '/api/revision': body = { revision: 1 }; break;
				case '/api/count': body = { count: 0 }; break;
				case '/api/search': body = []; break;
			}
			await route.fulfill({ json: body });
		});
		await page.goto(search ? '/?account=personal&q=subject%3Atest' : '/', { waitUntil: 'networkidle' });
		const searches = () => requests.filter(r => r.path === '/api/search');
		const presets = () => requests.filter(r => r.path === '/api/queries');
		expect(presets()).toHaveLength(1);
		expect(searches()).toHaveLength(1);
		if (search) {
			expect(searches()[0].query).toBe('(subject:test) and tag:personal');
			expect(requests.filter(r => r.path === '/api/count').map(r => r.query).sort()).toEqual([
				'(subject:test) and tag:personal',
				'((subject:test) and tag:personal) and tag:unread',
				'((tag:personal and tag:inbox) and tag:personal) and tag:unread',
				'tag:personal and tag:draft'
			].sort());
		} else if (!unavailable) {
			expect(searches()[0].query).toBe('tag:personal and tag:inbox');
			expect(requests.filter(r => r.path === '/api/count').map(r => r.query).sort()).toEqual([
				'(tag:personal and tag:inbox) and tag:unread', 'tag:personal and tag:draft'
			].sort());
		} else {
			expect(searches()[0].query).toBe('tag:inbox');
			failPresets = false;
			await page.clock.fastForward(30_000);
			await expect.poll(() => searches().at(-1)?.query).toBe('tag:personal and tag:inbox');
			expect(presets()).toHaveLength(2);
		}
		errors.assertNoErrors('Android startup');
	});
}

test('Android signed-out startup waits for a tap before opening the browser', async ({ page }) => {
	await installMockAndroidRuntime(page, { noSavedSession: true });
	const signIns: string[] = [];
	await page.route('https://auth.example.com/api/oidc/pushed-authorization-request', (route) => {
		signIns.push(route.request().method());
		return route.fulfill({
			headers: { 'access-control-allow-origin': '*' },
			json: { request_uri: 'urn:example:unified-mail-test' }
		});
	});

	await page.goto('/', { waitUntil: 'networkidle' });
	const signIn = page.getByRole('button', { name: 'Sign in with passkey' });
	await expect(signIn).toBeVisible();
	expect(signIns).toEqual([]);

	await signIn.click();
	await expect(page.getByText('Finish signing in with your passkey, then return here.')).toBeVisible();
	expect(signIns).toEqual(['POST']);
});
