import { test, expect, type Page } from '@playwright/test';
import { collectPageErrors } from './helpers';

// Row interactions by input capability (hover toolbar for a mouse at any
// width, none for touch), the right-click row menu, spam reporting, the block
// dialog, unsubscribe, and the Settings blocklist.
//
// Every /api route is mocked, so these never touch the live store — the
// mutation endpoints just record what the UI sent. The served SPA is the only
// thing taken from the real (read-only) backend. Each test pins its own
// viewport, so they run once, in the desktop project.

const THREAD_ID = 'spam-unsub-thread';

const row = {
	thread: THREAD_ID,
	timestamp: 1_704_106_800,
	date_relative: 'now',
	matched: 2,
	total: 2,
	authors: 'News',
	subject: 'Weekly deals',
	tags: ['account-personal', 'inbox', 'unread'],
	in_inbox: true
};

function message(over: Record<string, unknown> & { id: string }) {
	return {
		timestamp: 1_704_106_800,
		tags: ['account-personal', 'inbox', 'unread'],
		from: 'News <news@mail.example.com>',
		to: 'Me <me@example.com>',
		cc: null,
		subject: 'Weekly deals',
		date: 'Mon, 1 Jan 2024 10:00:00 +0000',
		attachments: [],
		body_html: null,
		body_text: 'Deals inside.',
		depth: 0,
		unsubscribe: null,
		...over
	};
}

// Both unread, so both cards render expanded: one-click first, http-only last.
const messages = [
	message({
		id: 'one-click@example.com',
		unsubscribe: { one_click: true, http: 'https://example.com/u/1', mailto: null }
	}),
	message({
		id: 'http-only@example.com',
		from: 'Promo <promo@shop.example.org>',
		unsubscribe: { one_click: false, http: 'https://shop.example.org/unsub', mailto: null }
	})
];

interface Calls {
	posts: { path: string; method: string; body: unknown }[];
	searchRows: (typeof row)[];
	blocked: { pattern: string; created_at: number }[];
}

async function mockApi(page: Page): Promise<Calls> {
	const calls: Calls = {
		posts: [],
		searchRows: [row],
		blocked: [{ pattern: '*@spam.example.net', created_at: 1_704_000_000 }]
	};
	await page.route('**/api/**', async (route) => {
		const req = route.request();
		const path = new URL(req.url()).pathname;
		const method = req.method();
		if (method !== 'GET') {
			let body: unknown = null;
			try {
				body = req.postDataJSON();
			} catch {
				body = req.postData();
			}
			calls.posts.push({ path, method, body });
		}
		switch (path) {
			case '/api/search':
				return route.fulfill({ json: calls.searchRows });
			case '/api/config':
				return route.fulfill({
					json: {
						instance: 'test',
						accounts: [
							{
								name: 'personal',
								tag: 'account-personal',
								kind: 'lieer',
								label: 'Personal',
								short_label: 'P',
								address: 'me@example.com'
							}
						]
					}
				});
			case '/api/settings':
				return route.fulfill({
					json: {
						accounts: [
							{
								name: 'personal',
								address: 'me@example.com',
								label: 'Personal',
								short_label: 'P',
								display_name: null
							}
						],
						default_from: null
					}
				});
			case '/api/queries':
				return route.fulfill({
					json: {
						unified: {
							inbox: 'tag:inbox',
							unread: 'tag:unread',
							flagged: 'tag:flagged',
							sent: 'tag:sent',
							drafts: 'tag:draft',
							all: '*',
							spam: 'tag:spam'
						}
					}
				});
			case '/api/health':
				return route.fulfill({
					json: {
						accounts: {},
						db: { count: 1, uuid: 'test', revision: 1 },
						now: 1_704_106_800,
						counts: { inbox: 1, unread: 1 }
					}
				});
			case '/api/revision':
				return route.fulfill({ json: { count: 1, uuid: 'test', revision: 1 } });
			case '/api/count':
				return route.fulfill({ json: { count: 1 } });
			case '/api/snippets':
				return route.fulfill({ json: { [THREAD_ID]: 'Deals inside.' } });
			case `/api/thread/${THREAD_ID}`:
				return route.fulfill({ json: { thread_id: THREAD_ID, messages, in_inbox: true } });
			case '/api/tag':
				return route.fulfill({ json: { ok: true } });
			case '/api/archive':
				return route.fulfill({ json: { ok: true, personal: true } });
			case '/api/spam':
			case '/api/notspam':
				calls.searchRows = [];
				return route.fulfill({ json: { ok: true, personal: true } });
			case '/api/unsubscribe':
				return route.fulfill({ json: { ok: true, method: 'one_click' } });
			case '/api/blocklist': {
				const patterns = ((calls.posts.at(-1)?.body ?? {}) as { patterns?: string[] }).patterns;
				if (method === 'POST') {
					for (const p of patterns ?? []) calls.blocked.unshift({ pattern: p, created_at: 1 });
					return route.fulfill({ json: { blocked: calls.blocked, moved: 3 } });
				}
				if (method === 'DELETE') {
					calls.blocked = calls.blocked.filter((b) => !(patterns ?? []).includes(b.pattern));
				}
				return route.fulfill({ json: { blocked: calls.blocked } });
			}
		}
		return route.fulfill({ json: {} });
	});
	return calls;
}

test.beforeEach(({}, testInfo) => {
	test.skip(testInfo.project.name !== 'desktop', 'pins its own viewport; one project is enough');
});

test('mouse at 700px: stacked rows keep the hover toolbar', async ({ page }) => {
	const errs = collectPageErrors(page);
	await page.setViewportSize({ width: 700, height: 800 });
	await mockApi(page);
	await page.goto('/', { waitUntil: 'networkidle' });

	const first = page.locator('[data-row-index="0"]');
	const actions = first.locator('[data-row-actions]');
	// Stacked (phone-style) layout at this width...
	await expect(first.getByRole('button', { name: /Weekly deals/ }).locator('visible=true')).toHaveCount(1);
	await expect(first.locator(':scope > button')).toBeHidden(); // single-line row
	// ...but a mouse still gets the toolbar on hover, and only on hover.
	await expect(actions).toBeHidden();
	await first.hover();
	await expect(actions).toBeVisible();
	await expect(actions.getByRole('button', { name: 'Archive' })).toBeVisible();
	await expect(actions.getByRole('button', { name: 'Delete' })).toBeVisible();
	await expect(actions.getByRole('button', { name: 'Mark read' })).toBeVisible();

	errs.assertNoErrors('hover toolbar at 700px');
});

test('touch device at desktop width: no hover toolbar, swipe archives', async ({ browser }) => {
	const context = await browser.newContext({
		baseURL: test.info().project.use.baseURL,
		viewport: { width: 1280, height: 800 },
		hasTouch: true,
		isMobile: true
	});
	const page = await context.newPage();
	const errs = collectPageErrors(page);
	const calls = await mockApi(page);
	await page.goto('/', { waitUntil: 'networkidle' });
	const first = page.locator('[data-row-index="0"]');
	await expect(first).toBeVisible();
	await first.hover();
	// (hover: none) → the toolbar is not even laid out.
	await expect(first.locator('[data-row-actions]')).toHaveCSS('display', 'none');

	// The single-line row swipes for touch, just like the stacked one.
	const line = first.locator(':scope > button');
	const box = (await line.boundingBox())!;
	const y = box.y + box.height / 2;
	const ev = (x: number) => ({ pointerId: 7, pointerType: 'touch', clientX: x, clientY: y, bubbles: true });

	// The right-click menu is mouse-only: a touch long-press opens the action
	// sheet instead (long-press-snooze.spec.ts covers the sheet itself).
	await line.dispatchEvent('pointerdown', ev(box.x + 40));
	await page.waitForTimeout(900);
	await line.dispatchEvent('contextmenu', ev(box.x + 40));
	await line.dispatchEvent('pointerup', ev(box.x + 40));
	await expect(page.getByRole('menu')).toHaveCount(0);
	await expect(page.locator('[data-thread-actions]')).toBeVisible();
	await page.keyboard.press('Escape');
	await expect(page.locator('[data-thread-actions]')).toHaveCount(0);

	await line.dispatchEvent('pointerdown', ev(box.x + 40));
	await line.dispatchEvent('pointermove', ev(box.x + 300));
	await line.dispatchEvent('pointermove', ev(box.x + 700));
	await line.dispatchEvent('pointerup', ev(box.x + 700));
	await expect.poll(() => calls.posts.some((p) => p.path === '/api/archive')).toBe(true);
	await expect(page).not.toHaveURL(/\/thread\//);

	errs.assertNoErrors('touch at desktop width');
	await context.close();
});

test('right-click opens the row menu; Report spam removes the row', async ({ page }) => {
	const errs = collectPageErrors(page);
	await page.setViewportSize({ width: 1280, height: 800 });
	const calls = await mockApi(page);
	await page.goto('/', { waitUntil: 'networkidle' });

	const first = page.locator('[data-row-index="0"]');
	await first.click({ button: 'right' });
	const menu = page.getByRole('menu');
	await expect(menu).toBeVisible();
	for (const name of ['Archive', 'Mark read', 'Flag', 'Select', 'Report spam', 'Block sender…', 'Delete']) {
		await expect(menu.getByRole('menuitem', { name: new RegExp(`^${name}`) })).toBeVisible();
	}
	await menu.getByRole('menuitem', { name: /^Report spam/ }).click();
	await expect(page.getByText(row.subject)).toHaveCount(0);
	await expect
		.poll(() => calls.posts.find((p) => p.path === '/api/spam')?.body)
		.toEqual({ ids: [], threads: [THREAD_ID] });
	await expect(page.getByText('Reported as spam')).toBeVisible();

	errs.assertNoErrors('row context menu');
});

test('right-click works on the stacked layout too; ! reports spam', async ({ page }) => {
	const errs = collectPageErrors(page);
	await page.setViewportSize({ width: 700, height: 800 });
	const calls = await mockApi(page);
	await page.goto('/', { waitUntil: 'networkidle' });

	await page.locator('[data-row-index="0"]').click({ button: 'right' });
	await expect(page.getByRole('menu')).toBeVisible();
	await page.keyboard.press('Escape');
	await expect(page.getByRole('menu')).toHaveCount(0);

	await page.keyboard.press('j');
	await page.keyboard.press('!');
	await expect.poll(() => calls.posts.some((p) => p.path === '/api/spam')).toBe(true);

	errs.assertNoErrors('stacked context menu + ! shortcut');
});

test('unsubscribe: quiet header text, confirm popover, then Unsubscribed', async ({ page }) => {
	const errs = collectPageErrors(page);
	await page.setViewportSize({ width: 1280, height: 800 });
	const calls = await mockApi(page);
	await page.goto(`/thread/${THREAD_ID}`, { waitUntil: 'networkidle' });

	const oneClick = page.locator('[data-message-id="one-click@example.com"]');
	const trigger = oneClick.getByRole('button', { name: 'Unsubscribe', exact: true });
	await expect(trigger).toBeVisible();
	// Muted text, not a filled button.
	await expect(trigger).toHaveClass(/text-muted-foreground/);

	const popover = page.locator('[data-slot="popover-content"]');
	// Escape closes the popover only — it must not also mean "back to list".
	await trigger.click();
	await expect(popover).toBeVisible();
	await page.keyboard.press('Escape');
	await expect(popover).toHaveCount(0);
	await expect(page).toHaveURL(new RegExp(`/thread/${THREAD_ID}`));

	await trigger.click();
	await expect(popover.getByText('Unsubscribe from News?')).toBeVisible();
	await popover.getByRole('button', { name: 'Unsubscribe', exact: true }).click();
	await expect
		.poll(() => calls.posts.find((p) => p.path === '/api/unsubscribe')?.body)
		.toEqual({ id: 'one-click@example.com' });
	await expect(oneClick.getByText('Unsubscribed')).toBeVisible();

	// http-only: a link to the sender's page (opened outside the app), no POST.
	const httpOnly = page.locator('[data-message-id="http-only@example.com"]');
	const link = httpOnly.getByRole('link', { name: /Unsubscribe/ });
	await expect(link).toHaveAttribute('href', 'https://shop.example.org/unsub');
	await expect(link).toHaveAttribute('target', '_blank');

	errs.assertNoErrors('unsubscribe');
});

test('block dialog: pattern options, defaults, unsubscribe-instead, and the requests', async ({
	page
}) => {
	const errs = collectPageErrors(page);
	await page.setViewportSize({ width: 1280, height: 800 });
	const calls = await mockApi(page);
	await page.goto('/', { waitUntil: 'networkidle' });
	await page.locator('[data-row-index="0"] > button').click();
	await expect(page).toHaveURL(new RegExp(`/thread/${THREAD_ID}`));

	await page.locator('button[aria-label="More actions"]:visible').click();
	await page.getByRole('menuitem', { name: 'Block sender…' }).click();

	const dialog = page.getByRole('dialog', { name: 'Block sender' });
	await expect(dialog).toBeVisible();
	// The newest message not from us is the http-only Promo sender.
	await expect(dialog.getByRole('radio', { name: /This address/ })).toBeChecked();
	await expect(dialog.getByText('promo@shop.example.org', { exact: true })).toBeVisible();
	await expect(dialog.getByRole('radio', { name: /Everyone at shop\.example\.org/ })).toBeVisible();
	await expect(
		dialog.getByRole('radio', { name: /shop\.example\.org and its subdomains/ })
	).toBeVisible();
	await expect(dialog.getByRole('checkbox', { name: 'Move existing mail from them to Spam' })).toBeChecked();
	await expect(dialog.getByRole('checkbox', { name: 'Report this conversation as spam' })).toBeChecked();
	await expect(dialog.getByRole('button', { name: /Unsubscribe instead/ })).toBeVisible();

	await dialog.getByRole('radio', { name: /and its subdomains/ }).check();
	await dialog.getByRole('button', { name: 'Block', exact: true }).click();

	await expect
		.poll(() => calls.posts.find((p) => p.path === '/api/blocklist')?.body)
		.toEqual({ patterns: ['*@shop.example.org', '*@*.shop.example.org'], apply_existing: true });
	await expect
		.poll(() => calls.posts.find((p) => p.path === '/api/spam')?.body)
		.toEqual({ ids: messages.map((m) => m.id), threads: [] });
	// Reporting the conversation returns to the list.
	await expect(page).toHaveURL(/\/(\?.*)?$/);

	errs.assertNoErrors('block dialog');
});

test('settings: blocked senders list and unblock', async ({ page }) => {
	const errs = collectPageErrors(page);
	await page.setViewportSize({ width: 1280, height: 800 });
	const calls = await mockApi(page);
	await page.goto('/settings', { waitUntil: 'networkidle' });

	const section = page.getByRole('region', { name: 'Blocked senders' });
	await expect(section.getByText('*@spam.example.net')).toBeVisible();
	await section.getByRole('button', { name: 'Unblock *@spam.example.net' }).click();
	await expect
		.poll(() => calls.posts.find((p) => p.method === 'DELETE')?.body)
		.toEqual({ patterns: ['*@spam.example.net'] });
	await expect(section.getByText('No blocked senders.', { exact: false })).toBeVisible();

	errs.assertNoErrors('settings blocklist');
});
