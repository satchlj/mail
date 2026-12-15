import { test, expect, type Browser, type Page } from '@playwright/test';
import { collectPageErrors, installMockAndroidRuntime } from './helpers';

// Export menus (thread overflow menus + the per-message menu) and delivery:
// a browser download, an error toast, and the Android cache-file + share
// sheet path. Every /api route is mocked, including the export endpoints, so
// nothing touches the live store. Each test pins its own viewport, so they run
// once, in the desktop project.

const THREAD_ID = 'export-thread';
const SUBJECT = 'Lunch plans';
const PDF_BYTES = '%PDF-1.4 export test ÿ';
const PDF_NAME = 'Lunch plans — café.pdf';

function message(id: string, from: string) {
	return {
		id,
		timestamp: 1_704_106_800,
		tags: ['account-personal', 'inbox', 'unread'],
		from,
		to: 'Me <me@example.com>',
		cc: null,
		subject: SUBJECT,
		date: 'Mon, 1 Jan 2024 10:00:00 +0000',
		attachments: [],
		body_html: null,
		body_text: 'Tacos?',
		depth: 0,
		unsubscribe: null
	};
}

// Both unread, so both cards render expanded.
const messages = [
	message('first@example.com', 'Ana <ana@example.com>'),
	message('second@example.com', 'Ben <ben@example.com>')
];

interface Exports {
	requests: string[];
}

async function mockApi(page: Page): Promise<Exports> {
	const exports: Exports = { requests: [] };
	await page.route('**/api/**', async (route) => {
		const url = new URL(route.request().url());
		const path = url.pathname;
		if (path.endsWith('/export')) {
			exports.requests.push(`${decodeURIComponent(path)}?${url.searchParams}`);
			await new Promise((resolve) => setTimeout(resolve, 400));
			if (url.searchParams.get('format') === 'pdf') {
				return route.fulfill({
					status: 200,
					headers: {
						'content-type': 'application/pdf',
						'content-disposition': `attachment; filename="Lunch plans - cafe.pdf"; filename*=UTF-8''${encodeURIComponent(PDF_NAME)}`
					},
					body: Buffer.from(PDF_BYTES, 'latin1')
				});
			}
			// A 504 with the API's own detail (a PDF render timeout) is not "server down".
			return route.fulfill({ status: 504, json: { detail: 'Could not render this message.' } });
		}
		switch (path) {
			case '/api/search':
				return route.fulfill({ json: [] });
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
			case '/api/queries':
				return route.fulfill({
					json: { unified: { inbox: 'tag:inbox', all: '*', spam: 'tag:spam' } }
				});
			case '/api/revision':
				return route.fulfill({ json: { count: 1, uuid: 'test', revision: 1 } });
			case '/api/count':
				return route.fulfill({ json: { count: 0 } });
			case `/api/thread/${THREAD_ID}`:
				return route.fulfill({ json: { thread_id: THREAD_ID, messages, in_inbox: true } });
			case '/api/tag':
				return route.fulfill({ json: { ok: true } });
			case '/api/contacts/is-saved':
				return route.fulfill({ json: { saved: true } });
		}
		return route.fulfill({ json: {} });
	});
	return exports;
}

const EXPORT_LABELS = (original: string) => ['PDF', 'Markdown', 'HTML', original];

async function openThreadExport(page: Page, how: 'click' | 'tap') {
	const more = page.getByRole('button', { name: 'More actions' }).locator('visible=true');
	await more[how]();
	await page.getByRole('menuitem', { name: 'Export' })[how]();
	return page.locator('[data-export-menu="thread"]');
}

test.beforeEach(({}, testInfo) => {
	test.skip(testInfo.project.name !== 'desktop', 'pins its own viewport; one project is enough');
});

test('desktop thread menu exports a PDF as a download', async ({ page }) => {
	const errs = collectPageErrors(page);
	const exports = await mockApi(page);
	await page.goto(`/thread/${THREAD_ID}`, { waitUntil: 'networkidle' });

	const submenu = await openThreadExport(page, 'click');
	await expect(submenu.getByRole('menuitem')).toHaveText(EXPORT_LABELS('Original (.mbox)'));

	const download = page.waitForEvent('download');
	await submenu.getByRole('menuitem', { name: 'PDF' }).click();
	await expect(page.getByText('Preparing PDF…')).toBeVisible();
	const file = await download;
	expect(file.suggestedFilename()).toBe(PDF_NAME);
	expect(exports.requests).toEqual([`/api/thread/${THREAD_ID}/export?format=pdf`]);
	await expect(page.getByText('Preparing PDF…')).toHaveCount(0);

	errs.assertNoErrors('desktop thread export');
});

test('per-message menu exports that message and reports a server error', async ({ page }) => {
	const errs = collectPageErrors(page);
	const exports = await mockApi(page);
	await page.goto(`/thread/${THREAD_ID}`, { waitUntil: 'networkidle' });

	const card = page.locator('[data-message-id="first@example.com"]');
	await card.getByRole('button', { name: 'Message actions' }).click();
	const submenu = page.locator('[data-export-menu="message"]');
	await expect(submenu.getByRole('menuitem')).toHaveText(EXPORT_LABELS('Original (.eml)'));
	await submenu.getByRole('menuitem', { name: 'Original (.eml)' }).click();

	await expect(page.getByText('Could not render this message.')).toBeVisible();
	await expect(page.getByText('Preparing original…')).toHaveCount(0);
	expect(exports.requests).toEqual(['/api/message/first@example.com/export?format=eml']);
	// The menu never toggled the card: it is still expanded.
	await expect(card.getByRole('button', { name: 'Collapse message' })).toBeVisible();

	errs.assertNoErrors('message export error');
});

async function touchPage(browser: Browser) {
	const context = await browser.newContext({
		baseURL: test.info().project.use.baseURL,
		viewport: { width: 390, height: 820 },
		hasTouch: true,
		isMobile: true
	});
	return { context, page: await context.newPage() };
}

test('phone menus open the export submenu on tap, fully on screen', async ({ browser }) => {
	const { context, page } = await touchPage(browser);
	const errs = collectPageErrors(page);
	await mockApi(page);
	await page.goto(`/thread/${THREAD_ID}`, { waitUntil: 'networkidle' });

	const onScreen = async (selector: string) => {
		const box = (await page.locator(selector).boundingBox())!;
		expect(box.x).toBeGreaterThanOrEqual(0);
		expect(box.x + box.width).toBeLessThanOrEqual(390);
	};

	const submenu = await openThreadExport(page, 'tap');
	await expect(submenu.getByRole('menuitem')).toHaveText(EXPORT_LABELS('Original (.mbox)'));
	await onScreen('[data-export-menu="thread"]');
	// Close the menus by reloading: a stray Escape is the thread page's "back".
	await page.reload({ waitUntil: 'networkidle' });
	await expect(submenu).toHaveCount(0);

	const card = page.locator('[data-message-id="second@example.com"]');
	const trigger = card.getByRole('button', { name: 'Message actions' });
	await expect(trigger).toBeVisible();
	await trigger.tap();
	await expect(page.locator('[data-export-menu="message"]').getByRole('menuitem')).toHaveText(
		EXPORT_LABELS('Original (.eml)')
	);
	await onScreen('[data-export-menu="message"]');

	errs.assertNoErrors('phone export menus');
	await context.close();
});

interface NativeCall {
	pluginName: string;
	methodName: string;
	options: Record<string, unknown> | undefined;
}

const nativeCalls = (page: Page) =>
	page.evaluate(() => (window as unknown as { __nativeCalls: NativeCall[] }).__nativeCalls);

test('android writes the export to the cache and opens the share sheet', async ({ page }) => {
	const errs = collectPageErrors(page);
	await page.setViewportSize({ width: 390, height: 820 });
	await installMockAndroidRuntime(page);
	await mockApi(page);
	const exportAuthorizations: string[] = [];
	page.on('request', (request) => {
		if (request.url().includes('/export?')) {
			exportAuthorizations.push(request.headers()['authorization'] ?? '');
		}
	});
	await page.goto(`/thread/${THREAD_ID}`, { waitUntil: 'networkidle' });

	const submenu = await openThreadExport(page, 'click');
	await submenu.getByRole('menuitem', { name: 'PDF' }).click();

	await expect
		.poll(async () => (await nativeCalls(page)).some((c) => c.pluginName === 'Share'))
		.toBe(true);
	const calls = await nativeCalls(page);
	expect(exportAuthorizations).toEqual(['Bearer restored-test-token']);
	// Old export directories are cleaned up opportunistically.
	expect(calls).toContainEqual(
		expect.objectContaining({
			pluginName: 'Filesystem',
			methodName: 'rmdir',
			options: expect.objectContaining({ path: 'exports/1000', recursive: true })
		})
	);
	const write = calls.find((c) => c.pluginName === 'Filesystem' && c.methodName === 'writeFile')!;
	expect(String(write.options?.path)).toMatch(new RegExp(`^exports/\\d+/${PDF_NAME}$`));
	expect(write.options?.directory).toBe('CACHE');
	expect(write.options?.data).toBe(Buffer.from(PDF_BYTES, 'latin1').toString('base64'));
	const share = calls.find((c) => c.pluginName === 'Share' && c.methodName === 'share')!;
	expect(share.options).toMatchObject({
		files: [`file:///data/user/0/app/cache/${String(write.options?.path)}`],
		title: SUBJECT
	});
	await expect(page.getByText('Preparing PDF…')).toHaveCount(0);

	errs.assertNoErrors('android export');
});

test('android share sheet dismissal is not an error', async ({ page }) => {
	const errs = collectPageErrors(page);
	await page.setViewportSize({ width: 390, height: 820 });
	await installMockAndroidRuntime(page, { shareCancels: true });
	await mockApi(page);
	await page.goto(`/thread/${THREAD_ID}`, { waitUntil: 'networkidle' });

	const submenu = await openThreadExport(page, 'click');
	await submenu.getByRole('menuitem', { name: 'PDF' }).click();
	await expect
		.poll(async () => (await nativeCalls(page)).some((c) => c.pluginName === 'Share'))
		.toBe(true);
	await page.waitForTimeout(300);
	await expect(page.locator('[data-sonner-toast]')).toHaveCount(0);

	errs.assertNoErrors('android share cancel');
});
