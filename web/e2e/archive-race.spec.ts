import { test, expect } from '@playwright/test';
import { collectPageErrors } from './helpers';

const fakeThread = {
	thread: 'archive-race-thread',
	timestamp: 1_704_106_800,
	date_relative: 'now',
	matched: 1,
	total: 1,
	authors: 'Alice',
	subject: 'Archive race',
	tags: ['account-personal', 'inbox', 'unread'],
	in_inbox: true
};

test('archive keeps its optimistic row and unread counts while the server is delayed', async ({
	page,
	viewport
}) => {
	test.skip((viewport?.width ?? 0) < 768, 'desktop archive button makes this race deterministic');
	const errs = collectPageErrors(page);
	let searchCalls = 0;
	let archiveCalls = 0;
	let healthCalls = 0;
	let archiveCompleted = false;
	let releaseStaleSearch!: () => void;
	const staleSearch = new Promise<void>((resolve) => (releaseStaleSearch = resolve));
	let releaseArchive!: () => void;
	const pendingArchive = new Promise<void>((resolve) => (releaseArchive = resolve));

	await page.route('**/api/**', async (route) => {
		const url = new URL(route.request().url());
		const path = url.pathname;
		if (path === '/api/search') {
			searchCalls += 1;
			if (searchCalls === 2) await staleSearch;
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
			healthCalls += 1;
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
			// Until Archive commits, this is deliberately stale server truth. A
			// background refresh must not overwrite the optimistic zero in the UI.
			await route.fulfill({ json: { count: archiveCompleted ? 0 : 1 } });
			return;
		}
		if (path === '/api/snippets') {
			await route.fulfill({ json: { [fakeThread.thread]: 'A test message' } });
			return;
		}
		if (path === '/api/sync') {
			await route.fulfill({
				json: {
					ran: true,
					busy: false,
					ok: true,
					timeout: false,
					results: {},
					revision: 1
				}
			});
			return;
		}
		if (path === `/api/thread/${fakeThread.thread}`) {
			await route.fulfill({
				json: {
					thread_id: fakeThread.thread,
					in_inbox: true,
					messages: [{ id: 'message-1' }]
				}
			});
			return;
		}
		if (path === '/api/archive') {
			archiveCalls += 1;
			await pendingArchive;
			archiveCompleted = true;
			await route.fulfill({ json: { personal: true } });
			return;
		}
		await route.fulfill({ json: {} });
	});

	await page.goto('/');
	const row = page.locator('[data-row-index]').filter({ hasText: fakeThread.subject });
	await expect(row).toBeVisible();
	await expect(page).toHaveTitle('Inbox (1)');
	const inboxNav = page.locator('nav button').filter({ hasText: 'Inbox' }).first();
	await expect(inboxNav.getByText('1', { exact: true })).toBeVisible();

	// Start a refresh whose response still contains the pre-archive inbox row.
	await page.getByRole('button', { name: 'Sync now' }).click();
	await expect.poll(() => searchCalls).toBe(2);

	await row.hover();
	await page.getByRole('button', { name: 'Archive', exact: true }).click();
	await expect.poll(() => archiveCalls).toBe(1);
	await expect(row).toHaveCount(0);
	await expect(page).toHaveTitle('Inbox');
	await expect(inboxNav.getByText('1', { exact: true })).toHaveCount(0);

	// Let a pre-archive search response and its follow-up health/count refresh
	// land while the mutation is still blocked. Neither the row nor the counts
	// may jump back to stale server truth.
	const healthBeforeRefresh = healthCalls;
	releaseStaleSearch();
	await expect.poll(() => healthCalls).toBeGreaterThan(healthBeforeRefresh);
	await expect(row).toHaveCount(0);
	await expect(page).toHaveTitle('Inbox');
	await expect(inboxNav.getByText('1', { exact: true })).toHaveCount(0);

	// Commit and reconcile against the now-current server count.
	releaseArchive();
	// Archive confirms silently; the settled row and a quiet toaster are the proof.
	await expect.poll(() => archiveCompleted).toBe(true);
	await expect(row).toHaveCount(0);
	await expect(page.locator('[data-sonner-toast]')).toHaveCount(0);
	await expect(page).toHaveTitle('Inbox');
	errs.assertNoErrors('archive with stale refresh');
});
