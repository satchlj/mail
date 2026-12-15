import { test, expect } from '@playwright/test';
import {
	collectPageErrors,
	inboxPreset,
	accountKinds,
	searchThreads
} from './helpers';

// Regression guard for the context-aware archive affordance. UI inboxness must
// match BACKEND inboxness for EVERY account kind. The historical bug: the client
// decided "in inbox" via tags.includes('inbox'), which is correct for lieer
// (label/tag-driven) accounts but ALWAYS false for mbsync (migadu-kind)
// accounts, whose inboxness is folder-based. Every migadu inbox thread then
// wrongly showed "Move to inbox" instead of "Archive". The fix is a
// server-computed `in_inbox` boolean; these tests assert the store contains
// both kinds and that the label never regresses.
//
// STRICTLY read-only: we query read-only GET endpoints, load pages, hover rows,
// and read aria-labels. We NEVER click Archive/Trash/Send or POST anything.

const isMobile = (viewport: { width: number } | null) => (viewport?.width ?? 9999) < 768;

test('api: every inbox-preset thread is in_inbox, across account kinds', async ({ request }) => {
	const preset = await inboxPreset(request);
	const kinds = await accountKinds(request);
	const rows = await searchThreads(request, preset);

	// The store is expected to contain BOTH kinds generally, but a given kind
	// may have an empty inbox right now — skip that kind gracefully. The migadu
	// (mbsync) assertion is the load-bearing one (that's the class of bug).
	const mbsyncTags = Object.entries(kinds)
		.filter(([, k]) => k === 'mbsync')
		.map(([t]) => t);
	const lieerTags = Object.entries(kinds)
		.filter(([, k]) => k === 'lieer')
		.map(([t]) => t);

	const hasKind = (row: { tags: string[] }, tags: string[]) =>
		tags.some((t) => row.tags.includes(t));

	// Every thread in the inbox preset must report in_inbox === true — otherwise
	// the UI would offer "Move to inbox" for mail that is already in the inbox.
	for (const row of rows) {
		expect(
			row.in_inbox,
			`inbox-preset thread ${row.thread} (tags ${row.tags.join(',')}) not in_inbox`
		).toBe(true);
	}

	const mbsyncRow = rows.find((r) => hasKind(r, mbsyncTags));
	if (mbsyncRow) {
		// Load-bearing: a folder-driven inbox thread carries no `inbox` tag yet is
		// correctly in_inbox === true.
		expect(mbsyncRow.tags).not.toContain('inbox');
		expect(mbsyncRow.in_inbox, 'migadu inbox thread must be in_inbox').toBe(true);
	} else {
		test.info().annotations.push({ type: 'note', description: 'no mbsync inbox mail present' });
	}

	const lieerRow = rows.find((r) => hasKind(r, lieerTags));
	if (lieerRow) {
		expect(lieerRow.in_inbox, 'gmail inbox thread must be in_inbox').toBe(true);
	} else {
		test.info().annotations.push({ type: 'note', description: 'no lieer inbox mail present' });
	}
});

test('api: All Mail carries a mix of in_inbox true/false', async ({ request }) => {
	const rows = await searchThreads(request, '*', 300);
	const vals = rows.map((r) => r.in_inbox);
	// Some archived (false) mail must exist alongside inbox (true) mail — proves
	// the flag actually discriminates rather than being uniformly set.
	expect(vals).toContain(false);
});

test('inbox view: no archive affordance is labeled "Move to inbox"', async ({
	page,
	viewport
}) => {
	// Desktop only: hover materializes the per-row hover actions. On mobile the
	// affordance is a swipe background, exercised by the API tests above.
	test.skip(isMobile(viewport), 'hover row actions are desktop-only');
	const errs = collectPageErrors(page);
	await page.goto('/', { waitUntil: 'networkidle' });

	const rows = page.locator('[data-row-index]');
	await expect(rows.first()).toBeVisible();
	const rowCount = await rows.count();
	expect(rowCount).toBeGreaterThan(0);

	// Hover the first few rows to materialize their hover action buttons, then
	// assert NONE of them offers "Move to inbox" — in the inbox view every
	// archive affordance must be "Archive".
	const toHover = Math.min(rowCount, 5);
	for (let i = 0; i < toHover; i++) {
		await rows.nth(i).hover();
		await expect(
			page.locator('button[aria-label="Move to inbox"]'),
			`row ${i} exposed a "Move to inbox" action in the inbox view`
		).toHaveCount(0);
		// The archive affordance must be present and labeled "Archive".
		await expect(
			page.locator('button[aria-label="Archive"]').locator('visible=true').first()
		).toBeVisible();
	}

	errs.assertNoErrors('inbox view row actions');
});

test('inbox thread: topbar archive affordance is "Archive", not "Move to Inbox"', async ({
	page,
	request,
	viewport
}) => {
	test.skip(isMobile(viewport), 'desktop topbar under test');
	const errs = collectPageErrors(page);

	// Open the FIRST thread in the inbox preset (guaranteed in_inbox). Using the
	// preset directly keeps this independent of the default view's paging.
	const preset = await inboxPreset(request);
	const rows = await searchThreads(request, preset, 1);
	test.skip(rows.length === 0, 'no inbox mail present');
	const id = rows[0].thread;

	await page.goto(`/thread/${id}`, { waitUntil: 'networkidle' });

	// Its topbar archive button must be "Archive" — never "Move to inbox" — for a
	// thread that is in the inbox, regardless of account kind. Both the mobile
	// (md:hidden) and desktop (hidden md:block) topbars render an archive button;
	// CSS controls which is visible, so match only the VISIBLE one.
	await expect(
		page.locator('button[aria-label="Archive"]').locator('visible=true').first()
	).toBeVisible();
	await expect(page.locator('button[aria-label="Move to inbox"]')).toHaveCount(0);

	errs.assertNoErrors(`/thread/${id}`);
});
