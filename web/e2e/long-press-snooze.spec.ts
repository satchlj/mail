import { test, expect, type Browser, type Locator, type Page } from '@playwright/test';
import { collectPageErrors } from './helpers';

// Press-and-hold row actions (touch) and Snooze.
//
// Every /api route is mocked, so nothing here reaches the live store — the
// mutation endpoints (including /api/snooze, which the real server may not
// have yet) just record what the UI sent. The served SPA is the only thing
// taken from the real (read-only) backend. Each test pins its own viewport, so
// they run once, in the desktop project.

const THREAD_ID = 'long-press-snooze-thread';

const row = {
	thread: THREAD_ID,
	timestamp: 1_704_106_800,
	date_relative: 'now',
	matched: 1,
	total: 1,
	authors: 'Alice',
	subject: 'Lunch on Friday?',
	tags: ['account-personal', 'inbox', 'unread'],
	in_inbox: true
} as Record<string, unknown>;

const message = {
	id: 'lunch@example.com',
	timestamp: 1_704_106_800,
	tags: ['account-personal'],
	from: 'Alice <alice@example.com>',
	to: 'Me <me@example.com>',
	cc: null,
	subject: 'Lunch on Friday?',
	date: 'Mon, 1 Jan 2024 10:00:00 +0000',
	attachments: [],
	body_html: null,
	body_text: 'Are you free?',
	depth: 0,
	unsubscribe: null
};

/** The row menu's actions, in order (the sheet must match it exactly). */
const ACTIONS = [
	'Archive',
	'Snooze…',
	'Mark read',
	'Flag',
	'Select',
	'Report spam',
	'Block sender…',
	'Delete'
];

interface Calls {
	posts: { path: string; body: unknown }[];
	searchRows: Record<string, unknown>[];
	thread: Record<string, unknown>;
}

async function mockApi(page: Page): Promise<Calls> {
	const calls: Calls = {
		posts: [],
		searchRows: [row],
		thread: { thread_id: THREAD_ID, messages: [message], in_inbox: true }
	};
	await page.route('**/api/**', async (route) => {
		const req = route.request();
		const path = new URL(req.url()).pathname;
		if (req.method() !== 'GET') {
			let body: unknown = null;
			try {
				body = req.postDataJSON();
			} catch {
				body = req.postData();
			}
			calls.posts.push({ path, body });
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
				return route.fulfill({ json: { accounts: [], default_from: null } });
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
				return route.fulfill({ json: { [THREAD_ID]: 'Are you free?' } });
			case `/api/thread/${THREAD_ID}`:
				return route.fulfill({ json: calls.thread });
			case '/api/snooze': {
				const { until } = req.postDataJSON() as { until: number };
				calls.searchRows = [];
				return route.fulfill({ json: { ok: true, personal: true, until } });
			}
			case '/api/unarchive':
				calls.searchRows = [{ ...row, tags: ['account-personal', 'inbox'] }];
				return route.fulfill({ json: { ok: true, personal: true } });
			case '/api/tag':
				return route.fulfill({ json: { ok: true } });
		}
		return route.fulfill({ json: {} });
	});
	return calls;
}

async function touchPage(browser: Browser, width: number) {
	const context = await browser.newContext({
		baseURL: test.info().project.use.baseURL,
		viewport: { width, height: 820 },
		hasTouch: true,
		isMobile: true
	});
	return { context, page: await context.newPage() };
}

/** Touch pointer events at a point of `target` (dispatched, as elsewhere). */
function touch(target: Locator, pointerId: number) {
	return async (type: string, x: number, y: number) =>
		target.dispatchEvent(type, {
			pointerId,
			pointerType: 'touch',
			isPrimary: true,
			clientX: x,
			clientY: y,
			bubbles: true
		});
}

async function center(target: Locator) {
	const box = (await target.boundingBox())!;
	return { x: box.x + box.width / 2, y: box.y + box.height / 2 };
}

/** The labels of the open action sheet's buttons, in order. */
async function sheetActions(page: Page): Promise<string[]> {
	const sheet = page.locator('[data-thread-actions]');
	return (await sheet.getByRole('button').allInnerTexts()).map((t) => t.trim());
}

test.beforeEach(({}, testInfo) => {
	test.skip(testInfo.project.name !== 'desktop', 'pins its own viewport; one project is enough');
});

test('touch: press and hold opens the action sheet on both layouts; movement cancels it', async ({
	browser
}) => {
	const { context, page } = await touchPage(browser, 390);
	const errs = collectPageErrors(page);
	const calls = await mockApi(page);
	await page.goto('/', { waitUntil: 'networkidle' });

	// Stacked layout.
	const stackedRow = page.locator('[data-row-index="0"] > div > button:visible');
	await expect(stackedRow).toBeVisible();
	let p = await center(stackedRow);
	const hold = touch(stackedRow, 11);
	await hold('pointerdown', p.x, p.y);
	await page.waitForTimeout(700);
	const sheet = page.locator('[data-thread-actions]');
	await expect(sheet).toBeVisible();
	await expect(sheet.getByText('Alice')).toBeVisible();
	await expect(sheet.getByText('Lunch on Friday?')).toBeVisible();
	expect(await sheetActions(page)).toEqual(ACTIONS);
	// Releasing (and its compatibility click) neither opens nor selects.
	await hold('pointerup', p.x, p.y);
	await stackedRow.dispatchEvent('click', { detail: 1, bubbles: true });
	await expect(page).not.toHaveURL(/\/thread\//);
	await expect(page.getByRole('button', { name: 'Exit select mode' })).toHaveCount(0);
	await page.keyboard.press('Escape');
	await expect(sheet).toHaveCount(0);

	// A scroll before the hold time disarms it.
	const scroll = touch(stackedRow, 12);
	await scroll('pointerdown', p.x, p.y);
	await scroll('pointermove', p.x, p.y + 30);
	await page.waitForTimeout(700);
	await expect(sheet).toHaveCount(0);
	await scroll('pointercancel', p.x, p.y + 30);

	// A plain tap still opens the thread.
	const tap = touch(stackedRow, 13);
	await tap('pointerdown', p.x, p.y);
	await tap('pointerup', p.x, p.y);
	await expect(page).toHaveURL(/\/thread\//);
	await page.goBack();

	// Single-line layout (a touch tablet): same sheet.
	await page.setViewportSize({ width: 1280, height: 820 });
	const lineRow = page.locator('[data-row-index="0"] > button:visible');
	await expect(lineRow).toBeVisible();
	p = await center(lineRow);
	const lineHold = touch(lineRow, 14);
	await lineHold('pointerdown', p.x, p.y);
	await page.waitForTimeout(700);
	await expect(sheet).toBeVisible();
	expect(await sheetActions(page)).toEqual(ACTIONS);
	await lineHold('pointerup', p.x, p.y);
	await lineRow.dispatchEvent('click', { detail: 1, bubbles: true });
	await expect(page).not.toHaveURL(/\/thread\//);
	await page.keyboard.press('Escape');
	await expect(sheet).toHaveCount(0);

	expect(calls.posts).toEqual([]);
	errs.assertNoErrors('press and hold');
	await context.close();
});

test('touch: Snooze… from the sheet snoozes, and Undo moves it back', async ({ browser }) => {
	const { context, page } = await touchPage(browser, 390);
	const errs = collectPageErrors(page);
	const calls = await mockApi(page);
	await page.goto('/', { waitUntil: 'networkidle' });

	const stackedRow = page.locator('[data-row-index="0"] > div > button:visible');
	const p = await center(stackedRow);
	const hold = touch(stackedRow, 21);
	await hold('pointerdown', p.x, p.y);
	await page.waitForTimeout(700);
	await hold('pointerup', p.x, p.y);
	await page.locator('[data-thread-actions]').getByRole('button', { name: 'Snooze…' }).click();

	const picker = page.getByRole('dialog', { name: 'Snooze' });
	await expect(picker).toBeVisible();
	for (const name of ['In 3 hours', 'Tomorrow', 'Next week', 'Pick date & time…']) {
		await expect(picker.getByRole('button', { name: new RegExp(`^${name}`) })).toBeVisible();
	}
	const tomorrow = await page.evaluate(() => {
		const d = new Date();
		d.setDate(d.getDate() + 1);
		d.setHours(8, 0, 0, 0);
		return Math.floor(d.getTime() / 1000);
	});
	await picker.getByRole('button', { name: /^Tomorrow/ }).click();

	await expect
		.poll(() => calls.posts.find((c) => c.path === '/api/snooze')?.body)
		.toEqual({ ids: [], threads: [THREAD_ID], until: tomorrow });
	await expect(page.getByText('Lunch on Friday?')).toHaveCount(0);
	await expect(page.getByText('Snoozed until', { exact: false })).toBeVisible();

	await page.getByRole('button', { name: 'Undo' }).click();
	await expect
		.poll(() => calls.posts.find((c) => c.path === '/api/unarchive')?.body)
		.toEqual({ ids: [], threads: [THREAD_ID] });
	await expect(stackedRow).toContainText('Lunch on Friday?');
	// Back in the inbox, read (snoozing marked it read; un-archiving keeps that).
	await expect(stackedRow).not.toHaveClass(/border-l-primary/);

	errs.assertNoErrors('snooze from the sheet');
	await context.close();
});

test('mouse: row menu offers Snooze…, b opens the picker, bulk bar snoozes', async ({ page }) => {
	const errs = collectPageErrors(page);
	await page.setViewportSize({ width: 1280, height: 800 });
	const calls = await mockApi(page);
	await page.goto('/', { waitUntil: 'networkidle' });

	// Right-click menu: same actions, same order, now with Snooze….
	await page.locator('[data-row-index="0"]').click({ button: 'right' });
	const menu = page.getByRole('menu');
	await expect(menu).toBeVisible();
	const items = (await menu.getByRole('menuitem').allInnerTexts()).map((t) =>
		t.split('\n')[0].trim()
	);
	expect(items).toEqual(ACTIONS);
	await page.keyboard.press('Escape');
	await expect(menu).toHaveCount(0);

	// `b` on the cursor row opens the picker (a dialog at this width).
	await page.keyboard.press('j');
	await page.keyboard.press('b');
	const picker = page.getByRole('dialog', { name: 'Snooze' });
	await expect(picker).toBeVisible();
	await picker.getByRole('button', { name: 'Pick date & time…' }).click();
	await expect(picker.getByLabel('Snooze until')).toBeVisible();
	await expect(picker.getByRole('button', { name: 'Snooze', exact: true })).toBeEnabled();
	await page.keyboard.press('Escape');
	await expect(picker).toHaveCount(0);

	// Bulk bar: select the row, Snooze → Next week.
	await page.locator('[data-row-index="0"] > button span[role="presentation"]').click();
	await page.getByRole('button', { name: 'Snooze', exact: true }).click();
	await expect(picker).toBeVisible();
	await picker.getByRole('button', { name: /^Next week/ }).click();
	await expect
		.poll(() => calls.posts.find((c) => c.path === '/api/snooze')?.body)
		.toMatchObject({ ids: [], threads: [THREAD_ID] });
	expect(calls.posts.filter((c) => c.path === '/api/snooze')).toHaveLength(1);

	errs.assertNoErrors('mouse snooze surfaces');
});

test('snoozed threads show their wake-up time in the row and the thread view', async ({ page }) => {
	const errs = collectPageErrors(page);
	await page.setViewportSize({ width: 1280, height: 800 });
	const calls = await mockApi(page);
	const until = Math.floor(Date.now() / 1000) + 2 * 86_400;
	calls.searchRows = [
		{ ...row, tags: ['account-personal'], in_inbox: false, snoozed_until: until }
	];
	calls.thread = { ...calls.thread, in_inbox: false, snoozed_until: until };

	await page.goto('/?folder=all', { waitUntil: 'networkidle' });
	const snoozed = page.locator('[data-row-index="0"] [data-snoozed]:visible');
	await expect(snoozed).toHaveCount(1);
	await expect(snoozed).toHaveAttribute('title', /^Snoozed until /);

	await page.setViewportSize({ width: 390, height: 820 });
	await expect(page.locator('[data-row-index="0"] [data-snoozed]:visible')).toHaveCount(1);

	await page.goto(`/thread/${THREAD_ID}?folder=all`, { waitUntil: 'networkidle' });
	const note = page.locator('[data-snoozed]:visible');
	await expect(note).toHaveCount(1);
	await expect(note).toContainText('Snoozed until');
	await page.setViewportSize({ width: 1280, height: 800 });
	await expect(note).toHaveCount(1);
	await expect(note).toContainText('Snoozed until');

	errs.assertNoErrors('snoozed indicators');
});
