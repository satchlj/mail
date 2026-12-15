import { test, expect, type Page } from '@playwright/test';
import { collectPageErrors } from './helpers';

// POST /api/sync is a MUTATION (it runs a real mail-sync), so — unlike the rest
// of the suite, which hits the live read-only server — these tests ROUTE-MOCK
// /api/sync with page.route() and never let a real sync fire. Everything else
// (search, config, health) still hits the live read-only server so the page
// mounts normally.
//
// The three cases mirror the blocking-sync contract:
//   (a) success  → spinner appears then clears well under 5s + a refetch fires.
//   (b) per-account exit:1 → an error toast labelled with the account.
//   (c) busy     → spinner clears, no error toast.

const isMobile = (viewport: { width: number } | null) => (viewport?.width ?? 9999) < 768;

/** The visible "Sync now" button (mobile Header + desktop +page both label it
 *  "Sync now"; CSS controls which is visible). */
function syncButton(page: Page) {
	return page.locator('button[aria-label="Sync now"]').locator('visible=true').first();
}

/** First account's display label from the live read-only /api/config. */
async function firstAccountLabel(page: Page): Promise<{ name: string; label: string }> {
	const cfg = (await (await page.request.get('/api/config')).json()) as {
		accounts: Array<{ name: string; label: string }>;
	};
	expect(cfg.accounts.length).toBeGreaterThan(0);
	return { name: cfg.accounts[0].name, label: cfg.accounts[0].label };
}

test('sync: success clears the spinner under 5s and refetches', async ({ page, viewport }) => {
	test.skip(isMobile(viewport), 'one viewport is enough for the sync contract');
	const errs = collectPageErrors(page);
	await page.goto('/', { waitUntil: 'networkidle' });
	const { name } = await firstAccountLabel(page);

	// Mock a successful sync that takes 500ms, so we can observe the spinner
	// appear then clear. Count the post-sync refetch (a /api/search GET).
	let searchAfterSync = 0;
	const syncStarted = { at: 0 };
	await page.route('**/api/sync', async (route) => {
		syncStarted.at = Date.now();
		await new Promise((r) => setTimeout(r, 500));
		await route.fulfill({
			json: {
				ran: true,
				busy: false,
				ok: true,
				timeout: false,
				results: { [name]: { exit: 0, duration: 4.2, attempted: true } },
				revision: 12345
			}
		});
	});
	await page.route('**/api/search**', async (route) => {
		if (syncStarted.at) searchAfterSync++;
		await route.continue();
	});

	const btn = syncButton(page);
	await btn.click();

	// Spinner (animate-spin on the RefreshCw icon) shows while syncing…
	await expect(btn.locator('.animate-spin')).toBeVisible();
	// …and clears well under 5s once the mocked sync resolves.
	await expect(btn.locator('.animate-spin')).toHaveCount(0, { timeout: 5000 });

	// A refetch fired after the sync landed.
	await expect.poll(() => searchAfterSync).toBeGreaterThan(0);

	errs.assertNoErrors('sync success');
});

test('sync: a per-account failure raises an error toast with the account label', async ({
	page,
	viewport
}) => {
	test.skip(isMobile(viewport), 'one viewport is enough for the sync contract');
	const errs = collectPageErrors(page);
	await page.goto('/', { waitUntil: 'networkidle' });
	const { name, label } = await firstAccountLabel(page);

	await page.route('**/api/sync', async (route) => {
		await route.fulfill({
			json: {
				ran: true,
				busy: false,
				ok: false,
				timeout: false,
				results: { [name]: { exit: 1, duration: 3.0, attempted: true } },
				revision: 12345
			}
		});
	});

	await syncButton(page).click();

	// The toast names the failing account by its display label.
	await expect(page.getByText(`Sync failed for ${label}`)).toBeVisible();

	errs.assertNoErrors('sync per-account failure');
});

test('sync: a busy response clears the spinner with no error toast', async ({ page, viewport }) => {
	test.skip(isMobile(viewport), 'one viewport is enough for the sync contract');
	const errs = collectPageErrors(page);
	await page.goto('/', { waitUntil: 'networkidle' });

	await page.route('**/api/sync', async (route) => {
		await route.fulfill({
			json: {
				ran: false,
				busy: true,
				ok: true, // the daemon's run finished within the wait window
				timeout: false,
				results: {},
				revision: 12345
			}
		});
	});

	const btn = syncButton(page);
	await btn.click();

	// The spinner clears (sync resolved) and NO error toast appears.
	await expect(btn.locator('.animate-spin')).toHaveCount(0, { timeout: 5000 });
	await expect(page.getByText(/Sync failed/)).toHaveCount(0);

	errs.assertNoErrors('sync busy');
});
