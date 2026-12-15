import { test, expect } from '@playwright/test';
import {
	collectPageErrors,
	firstThreadId,
	installMockAndroidRuntime,
	REFRESHED_TOKEN
} from './helpers';

// Every test in this suite runs at two viewports (see playwright.config.ts
// projects: desktop 1280x800, mobile 390x820). Everything here is STRICTLY
// read-only: we load pages, click things that only open UI, and read from
// read-only API endpoints. We never POST and never click Send/Archive/Trash.

const isMobile = (viewport: { width: number } | null) => (viewport?.width ?? 9999) < 768;

test('android cold start waits for the restored session before loading mail', async ({
	page,
	viewport
}) => {
	test.skip(!isMobile(viewport), 'native cold-start coverage only needs one viewport');

	// Secure storage intentionally resolves slowly, reproducing a real cold
	// launch while Android decrypts the token.
	await installMockAndroidRuntime(page, { secureStorageDelay: 800 });

	let searches = 0;
	page.on('request', (request) => {
		if (new URL(request.url()).pathname === '/api/search') searches += 1;
	});

	await page.goto('/', { waitUntil: 'domcontentloaded' });
	await expect(page.getByRole('heading', { name: 'Unified Mail' })).toBeVisible();
	await page.waitForTimeout(300);
	expect(searches).toBe(0);
	await expect(page.getByText("Couldn't load mail")).toHaveCount(0);

	// The fake bearer identity has no mailbox of its own, but reaching search
	// proves normal mail startup resumed after secure storage completed.
	await expect.poll(() => searches).toBeGreaterThan(0);
	await expect(page.getByRole('heading', { name: 'Inbox' })).toBeVisible();
	await expect(page.getByText("Couldn't load mail")).toHaveCount(0);
});

test('android opens into the inbox while an expired session refreshes', async ({
	page,
	viewport
}) => {
	test.skip(!isMobile(viewport), 'native session coverage only needs one viewport');
	// The sign-in server is slow; the app must not sit on its startup screen.
	await installMockAndroidRuntime(page, { tokenExpiresAt: Date.now() - 1_000, authDelay: 2_000 });
	const searchAuthorizations: string[] = [];
	page.on('request', (request) => {
		if (new URL(request.url()).pathname === '/api/search') {
			searchAuthorizations.push(request.headers()['authorization'] ?? '');
		}
	});

	await page.goto('/', { waitUntil: 'domcontentloaded' });
	await expect(page.getByRole('heading', { name: 'Inbox' })).toBeVisible({ timeout: 1_500 });
	await expect.poll(() => searchAuthorizations.length).toBeGreaterThan(0);
	expect(searchAuthorizations[0]).toBe(`Bearer ${REFRESHED_TOKEN}`);
	await expect(page.getByRole('heading', { name: 'Unified Mail' })).toHaveCount(0);
});

test('android keeps its saved login through a temporary refresh failure', async ({
	page,
	viewport
}) => {
	test.skip(!isMobile(viewport), 'native session coverage only needs one viewport');
	await installMockAndroidRuntime(page, {
		tokenExpiresAt: Date.now() - 1_000,
		failAuthServer: true
	});

	await page.goto('/', { waitUntil: 'domcontentloaded' });
	await expect(page.getByRole('heading', { name: 'Inbox' })).toBeVisible();
	await expect(page.getByRole('button', { name: 'Sign-in service not responding' })).toBeVisible();
	await expect(page.getByRole('button', { name: 'Sign in with passkey' })).toHaveCount(0);

	const calls = await page.evaluate(() =>
		(
			window as unknown as {
				__nativeCalls: Array<{ pluginName: string; methodName: string }>;
			}
		).__nativeCalls
	);
	expect(calls).not.toContainEqual(
		expect.objectContaining({ pluginName: 'SecureStorage', methodName: 'remove' })
	);
	expect(calls).not.toContainEqual(
		expect.objectContaining({ pluginName: 'Browser', methodName: 'open' })
	);
});

test('android drops a saved login that predates the resource grant', async ({
	page,
	viewport
}) => {
	test.skip(!isMobile(viewport), 'native session coverage only needs one viewport');
	// Authelia 4.39.23+ answers every API request made with such a token with a
	// login redirect, so the app must sign in again rather than try to use it.
	await installMockAndroidRuntime(page, { legacyGrant: true, failAuthServer: true });

	let searches = 0;
	page.on('request', (request) => {
		if (new URL(request.url()).pathname === '/api/search') searches += 1;
	});

	await page.goto('/', { waitUntil: 'domcontentloaded' });
	await expect
		.poll(() =>
			page.evaluate(() =>
				(
					window as unknown as {
						__nativeCalls: Array<{ pluginName: string; methodName: string }>;
					}
				).__nativeCalls.some(
					(call) => call.pluginName === 'SecureStorage' && call.methodName === 'remove'
				)
			)
		)
		.toBe(true);
	await page.waitForTimeout(300);
	expect(searches).toBe(0);
});

test('home: thread list renders with real mail, no page errors', async ({ page }) => {
	const errs = collectPageErrors(page);
	await page.goto('/', { waitUntil: 'networkidle' });

	// The store loaded real mail: at least one thread row is present.
	const rows = page.locator('[data-row-index]');
	await expect(rows.first()).toBeVisible();
	expect(await rows.count()).toBeGreaterThan(0);

	errs.assertNoErrors('/');
});

test('thread page: opens, no page errors, mobile shows back button', async ({
	page,
	request,
	viewport
}) => {
	const errs = collectPageErrors(page);
	const id = await firstThreadId(request);
	await page.goto(`/thread/${id}`, { waitUntil: 'networkidle' });

	if (isMobile(viewport)) {
		await expect(page.getByRole('button', { name: 'Back' })).toBeVisible();
	}

	errs.assertNoErrors(`/thread/${id}`);
});

test('mobile: burger opens the sidebar drawer (the drawer regression)', async ({
	page,
	viewport
}) => {
	test.skip(!isMobile(viewport), 'burger is mobile-only');
	const errs = collectPageErrors(page);
	await page.goto('/', { waitUntil: 'networkidle' });

	const burger = page.locator('button[aria-label="Open menu"]');
	await expect(burger).toBeVisible();
	await burger.click();

	// The Sheet drawer must actually mount and become visible — the exact
	// failure mode was a thrown pageerror on click leaving the drawer closed.
	const sheet = page.locator('[data-slot="sheet-content"], [role="dialog"]').first();
	await expect(sheet).toBeVisible();

	errs.assertNoErrors('mobile burger click');
});

test('mobile: account scope pill opens menu with account labels', async ({
	page,
	request,
	viewport
}) => {
	test.skip(!isMobile(viewport), 'account scope pill is mobile-only');
	const errs = collectPageErrors(page);
	await page.goto('/', { waitUntil: 'networkidle' });

	// Account labels come from the read-only /api/config endpoint. The scope
	// menu lists "All" plus each account's short_label.
	const cfg = (await (await request.get('/api/config')).json()) as {
		accounts: Array<{ short_label: string }>;
	};
	expect(cfg.accounts.length).toBeGreaterThan(0);

	const pill = page.locator('button[title="Account scope"]');
	await expect(pill).toBeVisible();
	await pill.click();

	const menu = page.getByRole('menu');
	await expect(menu).toBeVisible();
	// The menu lists "All" and each configured account's short_label.
	await expect(menu.getByText('All', { exact: true })).toBeVisible();
	await expect(
		menu.getByText(cfg.accounts[0].short_label, { exact: false }).first()
	).toBeVisible();

	errs.assertNoErrors('account scope menu');
});

test('mobile: merged top bar shows folder title with refresh reachable', async ({
	page,
	viewport
}) => {
	test.skip(!isMobile(viewport), 'merged top bar is mobile-only');
	const errs = collectPageErrors(page);
	await page.goto('/', { waitUntil: 'networkidle' });

	const header = page.locator('header');
	// One 52px bar: burger + scope pill (left), centered folder title, and
	// refresh / search / sync on the right. Selection is entered by row swipe.
	await expect(header.getByRole('heading', { name: 'Inbox' })).toBeVisible();
	await expect(header.locator('button[aria-label="Open menu"]')).toBeVisible();
	await expect(header.locator('button[title="Account scope"]')).toBeVisible();
	const refresh = header.locator('button[aria-label="Sync now"]');
	const search = header.locator('button[aria-label="Search"]');
	await expect(header.locator('button[aria-label="Select"]')).toHaveCount(0);
	await expect(refresh).toBeVisible();
	await expect(search).toBeVisible();

	// Everything fits the 390px viewport: no element hangs past the right edge.
	for (const el of [refresh, search]) {
		const box = await el.boundingBox();
		expect(box).not.toBeNull();
		expect(box!.x + box!.width).toBeLessThanOrEqual(viewport!.width + 1);
	}

	// The title is roughly centered in the bar (within 60px of true center).
	const titleBox = await header.getByRole('heading', { name: 'Inbox' }).boundingBox();
	expect(titleBox).not.toBeNull();
	const center = titleBox!.x + titleBox!.width / 2;
	expect(Math.abs(center - viewport!.width / 2)).toBeLessThanOrEqual(60);

	errs.assertNoErrors('merged top bar');
});

test('mobile: swipe-select highlights rows and shows touch action pill', async ({
	page,
	viewport
}) => {
	test.skip(!isMobile(viewport), 'select mode entry point is mobile-only');
	const errs = collectPageErrors(page);
	await page.goto('/', { waitUntil: 'networkidle' });

	// Left-swipe the first row far enough to commit. This replaces the old
	// destructive swipe and selects without mutating mail on the server.
	const row = page.locator('[data-row-index="0"] > div > button:visible');
	await expect(row).toHaveCount(1);
	await row.dispatchEvent('pointerdown', {
		pointerId: 1,
		pointerType: 'touch',
		clientX: 350,
		clientY: 80,
		bubbles: true
	});
	await row.dispatchEvent('pointermove', {
		pointerId: 1,
		pointerType: 'touch',
		clientX: 80,
		clientY: 82,
		bubbles: true
	});
	await row.dispatchEvent('pointerup', {
		pointerId: 1,
		pointerType: 'touch',
		clientX: 80,
		clientY: 82,
		bubbles: true
	});

	const count = page.locator('span:visible').filter({ hasText: /^\d+ selected$/ });
	await expect(count).toBeVisible();
	await expect(row).toHaveAttribute('aria-pressed', 'true');
	await expect(page.locator('[role="checkbox"]:visible')).toHaveCount(0);

	const pill = page.getByRole('toolbar', { name: 'Selected message actions' });
	const selectionControls = page.getByRole('toolbar', { name: 'Selection controls' });
	await expect(pill).toBeVisible();
	await expect(selectionControls).toBeVisible();
	for (const label of [
		'Archive selected',
		'Delete selected',
		'Mark selected read',
		'Mark selected unread',
		'Flag selected',
		'Unflag selected'
	]) {
		await expect(pill.getByRole('button', { name: label, exact: true })).toBeVisible();
	}

	// Some browsers emit a compatibility click after the swipe and some do not.
	// If one arrives it must be consumed without toggling the selected row back.
	await row.dispatchEvent('click', { detail: 1, bubbles: true });
	await expect(row).toHaveAttribute('aria-pressed', 'true');

	async function touchTap(pointerId: number) {
		await row.dispatchEvent('pointerdown', {
			pointerId,
			pointerType: 'touch',
			clientX: 180,
			clientY: 82,
			bubbles: true
		});
		await row.dispatchEvent('pointerup', {
			pointerId,
			pointerType: 'touch',
			clientX: 180,
			clientY: 82,
			bubbles: true
		});
		await row.dispatchEvent('click', { detail: 1, bubbles: true });
	}

	// One physical tap deselects exactly once, even with its follow-up click.
	await touchTap(2);
	await expect(row).toHaveAttribute('aria-pressed', 'false');
	await expect(page.locator('span:visible').filter({ hasText: '0 selected' })).toBeVisible();
	await expect(pill).toBeHidden();
	// And one more tap reselects exactly once.
	await touchTap(3);
	await expect(row).toHaveAttribute('aria-pressed', 'true');
	await expect(pill).toBeVisible();

	// Dragging vertically to scroll while selecting is not a tap and must leave
	// the row's selection unchanged.
	await row.dispatchEvent('pointerdown', {
		pointerId: 4,
		pointerType: 'touch',
		clientX: 180,
		clientY: 82,
		bubbles: true
	});
	await row.dispatchEvent('pointermove', {
		pointerId: 4,
		pointerType: 'touch',
		clientX: 182,
		clientY: 150,
		bubbles: true
	});
	await row.dispatchEvent('pointerup', {
		pointerId: 4,
		pointerType: 'touch',
		clientX: 182,
		clientY: 150,
		bubbles: true
	});
	await row.dispatchEvent('click', { detail: 1, bubbles: true });
	await expect(row).toHaveAttribute('aria-pressed', 'true');

	// The count must render on one line and the whole bottom dock must fit
	// without horizontal overflow. The floating action pill sits fully above it.
	const metrics = await count.evaluate((el) => {
		const bar = el.parentElement as HTMLElement;
		const r = el.getBoundingClientRect();
		return { height: r.height, barScroll: bar.scrollWidth, barClient: bar.clientWidth };
	});
	expect(metrics.height).toBeLessThan(30);
	expect(metrics.barScroll).toBeLessThanOrEqual(metrics.barClient + 1);
	const pillBox = await pill.boundingBox();
	const controlsBox = await selectionControls.boundingBox();
	expect(pillBox).not.toBeNull();
	expect(controlsBox).not.toBeNull();
	expect(pillBox!.y + pillBox!.height).toBeLessThan(controlsBox!.y);
	expect(controlsBox!.y + controlsBox!.height).toBeLessThanOrEqual(viewport!.height + 1);

	// Select/deselect all commits on touch pointerup and consumes the browser's
	// follow-up compatibility click, so one physical tap always means one toggle.
	async function touchTapSelectionControl(name: 'Select all' | 'Deselect all', pointerId: number) {
		const button = page.getByRole('button', { name, exact: true });
		const box = await button.boundingBox();
		expect(box).not.toBeNull();
		const clientX = box!.x + box!.width / 2;
		const clientY = box!.y + box!.height / 2;
		await button.dispatchEvent('pointerdown', {
			pointerId,
			pointerType: 'touch',
			clientX,
			clientY,
			bubbles: true
		});
		await button.dispatchEvent('pointerup', {
			pointerId,
			pointerType: 'touch',
			clientX,
			clientY,
			bubbles: true
		});
	}

	await touchTapSelectionControl('Select all', 5);
	const deselectAll = page.getByRole('button', { name: 'Deselect all', exact: true });
	await expect(deselectAll).toBeVisible();
	await deselectAll.dispatchEvent('click', { detail: 1, bubbles: true });
	await expect(deselectAll).toBeVisible();

	await touchTapSelectionControl('Deselect all', 6);
	const selectAll = page.getByRole('button', { name: 'Select all', exact: true });
	await expect(selectAll).toBeVisible();
	await selectAll.dispatchEvent('click', { detail: 1, bubbles: true });
	await expect(selectAll).toBeVisible();
	await expect(page.locator('span:visible').filter({ hasText: '0 selected' })).toBeVisible();
	await expect(pill).toBeHidden();
	await page.getByRole('button', { name: 'Exit select mode' }).click();
	await expect(page.getByRole('button', { name: 'Exit select mode' })).toHaveCount(0);

	errs.assertNoErrors('select mode bulk bar');
});

test('mobile: empty-state notmuch query does not overflow at 390px', async ({
	page,
	viewport
}) => {
	test.skip(!isMobile(viewport), 'overflow guard is for the 390px viewport');
	const errs = collectPageErrors(page);
	// A query that matches nothing forces the "No mail — you're clear" empty
	// state, which prints the (long, unbroken) notmuch query underneath. That
	// line must wrap, not push the page wider than the viewport.
	const noHits = 'subject:__unified_mail_no_such_thread_xyzzy__';
	await page.goto(`/?q=${encodeURIComponent(noHits)}`, { waitUntil: 'networkidle' });

	// The empty-state copy is visible (confirms we're on the empty state).
	await expect(page.getByText("No mail — you're clear")).toBeVisible();

	// The document must not scroll horizontally: scrollWidth fits the viewport.
	const overflow = await page.evaluate(() => {
		const el = document.documentElement;
		return { scrollWidth: el.scrollWidth, clientWidth: el.clientWidth };
	});
	expect(overflow.scrollWidth).toBeLessThanOrEqual(overflow.clientWidth + 1);

	errs.assertNoErrors('empty-state overflow');
});

test('search opens focused on the first click and with Cmd+K', async ({ page, viewport }) => {
	const errs = collectPageErrors(page);
	await page.goto('/', { waitUntil: 'networkidle' });

	if (isMobile(viewport)) {
		await page.locator('button[aria-label="Search"]').click();
	} else {
		await page.getByRole('button', { name: /Search mail/i }).click();
	}

	const dialog = page.getByRole('dialog').first();
	const searchInput = dialog.getByRole('combobox');
	await expect(dialog).toBeVisible();
	await expect(searchInput).toBeFocused();

	// The compact overlay header keeps the input alongside its filter control.
	const filterButton = dialog.getByRole('button', { name: 'Filter builder' });
	const [inputBox, filterBox] = await Promise.all([
		searchInput.boundingBox(),
		filterButton.boundingBox()
	]);
	expect(inputBox).not.toBeNull();
	expect(filterBox).not.toBeNull();
	expect(inputBox!.y).toBeLessThan(filterBox!.y + filterBox!.height);
	expect(filterBox!.y).toBeLessThan(inputBox!.y + inputBox!.height);

	await page.keyboard.press('Escape');
	await expect(dialog).toBeHidden();
	await page.keyboard.press('Meta+K');
	await expect(dialog).toBeVisible();
	await expect(searchInput).toBeFocused();

	errs.assertNoErrors('search dialog');
});

test('compose: From/To/Subject fields render, no page errors', async ({ page }) => {
	const errs = collectPageErrors(page);
	await page.goto('/compose', { waitUntil: 'networkidle' });

	// Both layouts (mobile md:hidden, desktop hidden md:block) render these
	// labels; CSS controls which is visible, so match only the visible one.
	const visibleText = (t: string) =>
		page.getByText(t, { exact: true }).locator('visible=true').first();
	await expect(visibleText('From')).toBeVisible();
	await expect(visibleText('To')).toBeVisible();
	await expect(visibleText('Subject')).toBeVisible();

	// Do NOT fill or submit anything — read-only smoke only.
	errs.assertNoErrors('/compose');
});
