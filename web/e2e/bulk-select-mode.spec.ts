import { test, expect, type Locator, type Page } from '@playwright/test';
import { collectPageErrors } from './helpers';

const fakeThread = {
	thread: 'bulk-select-mode-thread',
	timestamp: 1_704_106_800,
	date_relative: 'now',
	matched: 1,
	total: 1,
	authors: 'Alice',
	subject: 'Bulk selection lifecycle',
	tags: ['account-personal', 'inbox', 'unread'],
	in_inbox: true
};

const mutationPaths = new Set(['/api/archive', '/api/unarchive', '/api/trash', '/api/tag']);

async function swipeSelect(row: Locator, pointerId: number) {
	const box = await row.boundingBox();
	expect(box).not.toBeNull();
	const startX = box!.x + box!.width - 30;
	const endX = box!.x + 30;
	const y = box!.y + box!.height / 2;
	await row.dispatchEvent('pointerdown', {
		pointerId,
		pointerType: 'touch',
		clientX: startX,
		clientY: y,
		bubbles: true
	});
	await row.dispatchEvent('pointermove', {
		pointerId,
		pointerType: 'touch',
		clientX: endX,
		clientY: y,
		bubbles: true
	});
	await row.dispatchEvent('pointerup', {
		pointerId,
		pointerType: 'touch',
		clientX: endX,
		clientY: y,
		bubbles: true
	});
	await expect(row).toHaveAttribute('aria-pressed', 'true');
}

test('mobile: every successful bulk action exits select mode, but failure does not', async ({
	page,
	viewport
}) => {
	test.skip((viewport?.width ?? 9999) >= 768, 'mobile select mode is narrow-screen only');
	const errs = collectPageErrors(page);
	const calls = new Map<string, number>();
	let mutationGate: Promise<void> | null = null;
	let failNextMutation = false;
	let syncBusyNextMutation = false;

	await page.route('**/api/**', async (route) => {
		const path = new URL(route.request().url()).pathname;
		if (path === '/api/search') {
			await route.fulfill({ json: [fakeThread] });
			return;
		}
		if (path === '/api/config') {
			await route.fulfill({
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
			return;
		}
		if (path === '/api/settings') {
			await route.fulfill({ json: { accounts: [], default_from: null } });
			return;
		}
		if (path === '/api/queries') {
			await route.fulfill({
				json: {
					unified: {
						inbox: 'tag:inbox',
						unread: 'tag:unread',
						flagged: 'tag:flagged',
						sent: 'tag:sent',
						drafts: 'tag:draft',
						all: '*'
					}
				}
			});
			return;
		}
		if (path === '/api/health') {
			await route.fulfill({
				json: {
					accounts: {},
					db: { count: 1, uuid: 'test', revision: 1 },
					now: 1_704_106_800,
					counts: { inbox: 1, unread: 1 }
				}
			});
			return;
		}
		if (path === '/api/revision') {
			await route.fulfill({ json: { count: 1, uuid: 'test', revision: 1 } });
			return;
		}
		if (path === '/api/count') {
			await route.fulfill({ json: { count: 1 } });
			return;
		}
		if (path === '/api/snippets') {
			await route.fulfill({ json: { [fakeThread.thread]: 'A test message' } });
			return;
		}
		if (mutationPaths.has(path)) {
			calls.set(path, (calls.get(path) ?? 0) + 1);
			const gate = mutationGate;
			mutationGate = null;
			if (gate) await gate;
			if (syncBusyNextMutation) {
				syncBusyNextMutation = false;
				await route.fulfill({
					status: 503,
					json: { detail: 'mail sync is still running; try the action again' }
				});
			} else if (failNextMutation) {
				failNextMutation = false;
				await route.fulfill({ status: 500, json: { detail: 'Intentional test failure' } });
			} else {
				await route.fulfill({ json: path === '/api/tag' ? { ok: true } : { personal: true } });
			}
			return;
		}
		await route.fulfill({ json: {} });
	});

	const actions = [
		{ label: 'Archive selected', path: '/api/archive' },
		{ label: 'Delete selected', path: '/api/trash' },
		{ label: 'Mark selected read', path: '/api/tag' },
		{ label: 'Mark selected unread', path: '/api/tag' },
		{ label: 'Flag selected', path: '/api/tag' },
		{ label: 'Unflag selected', path: '/api/tag' }
	];

	for (const [index, action] of actions.entries()) {
		await page.goto('/', { waitUntil: 'networkidle' });
		const row = page.locator('[data-row-index="0"] > div > button:visible');
		await expect(row).toHaveCount(1);
		await swipeSelect(row, index + 1);
		const exit = page.getByRole('button', { name: 'Exit select mode' });
		await expect(exit).toBeVisible();

		let releaseMutation!: () => void;
		mutationGate = new Promise<void>((resolve) => (releaseMutation = resolve));
		const expectedCalls = (calls.get(action.path) ?? 0) + 1;
		await page.getByRole('button', { name: action.label, exact: true }).click();
		await expect.poll(() => calls.get(action.path) ?? 0).toBe(expectedCalls);
		// Selection mode must remain until the server confirms the operation.
		await expect(exit).toBeVisible();
		releaseMutation();
		await expect(exit).toHaveCount(0);
		await expect(page.getByRole('toolbar', { name: 'Selected message actions' })).toHaveCount(0);
		await expect(page.getByRole('button', { name: 'Compose' })).toBeVisible();
	}

	// A sync-busy response means the server did not begin the mutation. The API
	// client safely replays it, so delete completes without a manual retry or an
	// erroneous failure toast.
	await page.goto('/', { waitUntil: 'networkidle' });
	const retryRow = page.locator('[data-row-index="0"] > div > button:visible');
	await swipeSelect(retryRow, 98);
	syncBusyNextMutation = true;
	const expectedTrashCalls = (calls.get('/api/trash') ?? 0) + 2;
	await page.getByRole('button', { name: 'Delete selected', exact: true }).click();
	await expect.poll(() => calls.get('/api/trash') ?? 0).toBe(expectedTrashCalls);
	await expect(page.getByRole('button', { name: 'Exit select mode' })).toHaveCount(0);
	await expect(page.getByText('Failed to delete')).toHaveCount(0);

	// A failed action remains in select mode so the user can retry or dismiss it.
	await page.goto('/', { waitUntil: 'networkidle' });
	const row = page.locator('[data-row-index="0"] > div > button:visible');
	await swipeSelect(row, 99);
	failNextMutation = true;
	await page.getByRole('button', { name: 'Flag selected', exact: true }).click();
	await expect(page.getByText('Failed to update')).toBeVisible();
	await expect(page.getByRole('button', { name: 'Exit select mode' })).toBeVisible();
	await expect(row).toHaveAttribute('aria-pressed', 'true');

	errs.assertNoErrors('bulk selection completion lifecycle');
});
