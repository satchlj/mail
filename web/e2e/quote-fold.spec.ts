import { test, expect, type Page } from '@playwright/test';
import { collectPageErrors, installMockAndroidRuntime } from './helpers';

// Thread-view UX: trailing-quote folding + multi-message expand/scroll.
//
// Unlike the read-only smoke suite, these tests ROUTE-MOCK GET /api/thread/<id>
// so the message bodies are deterministic (the real store's threads aren't a
// stable fixture for "is this exact quoted line hidden?"). Everything else
// (config, health, snippets) still hits the live read-only server, so the page
// mounts normally. We never POST — the auto mark-read PATCH is harmless but we
// stub /api/tag to a no-op so it can't touch the real store.

/** Build one Message with sensible defaults. */
function msg(over: Partial<Record<string, unknown>> & { id: string }) {
	return {
		id: over.id,
		timestamp: 1_700_000_000,
		tags: ['inbox'],
		from: 'Alice <alice@example.com>',
		to: 'Bob <bob@example.com>',
		cc: null,
		subject: 'Test subject',
		date: 'Mon, 1 Jan 2024 10:00:00 +0000',
		attachments: [],
		body_html: null,
		body_text: null,
		depth: 0,
		...over
	};
}

/** Route-mock GET /api/thread/<THREAD_ID> with the given messages, and stub the
 *  mark-read PATCH /api/tag so it never reaches the live store. */
async function mockThread(page: Page, messages: ReturnType<typeof msg>[]) {
	await page.route('**/api/thread/**', async (route) => {
		await route.fulfill({
			json: { thread_id: THREAD_ID, messages, in_inbox: true }
		});
	});
	await page.route('**/api/tag', async (route) => {
		await route.fulfill({ json: { ok: true } });
	});
}

const THREAD_ID = 'deadbeef';

test('thread loading skeleton matches the known message count', async ({ page, viewport }) => {
	test.skip((viewport?.width ?? 9999) >= 768, 'navigation-state coverage only needs one viewport');
	const messages = Array.from({ length: 5 }, (_, i) =>
		msg({ id: `m${i + 1}`, subject: 'Five-message thread', body_text: `Message ${i + 1}` })
	);

	await page.route('**/api/search**', async (route) => {
		await route.fulfill({
			json: [
				{
					thread: THREAD_ID,
					timestamp: 1_700_000_000,
					date_relative: 'Jan 1',
					matched: 5,
					total: 5,
					authors: 'Alice',
					subject: 'Five-message thread',
					tags: ['inbox'],
					in_inbox: true
				}
			]
		});
	});

	let releaseThread!: () => void;
	const threadGate = new Promise<void>((resolve) => (releaseThread = resolve));
	await page.route('**/api/thread/**', async (route) => {
		await threadGate;
		await route.fulfill({ json: { thread_id: THREAD_ID, messages, in_inbox: true } });
	});

	await page.goto('/', { waitUntil: 'networkidle' });
	await page.locator('[data-row-index="0"] > div > button:visible').click();
	await expect(page).toHaveURL(new RegExp(`/thread/${THREAD_ID}`));
	await expect(page.locator('[data-thread-skeleton]')).toHaveCount(5);

	releaseThread();
	await expect(page.locator('[data-thread-skeleton]')).toHaveCount(0);
	await expect(page.getByText('Message 5', { exact: true })).toBeVisible();
});

// A top-posted plaintext reply: fresh text on top, an attribution line, then the
// quoted earlier message. The quoted lines must hide behind the ··· toggle.
const TOP_POSTED = [
	'Thanks, that works for me.',
	'',
	'On Mon, 1 Jan 2024, Alice wrote:',
	'> Are you free to meet Tuesday?',
	'> — Alice'
].join('\n');
const FRESH_LINE = 'Thanks, that works for me.';
const QUOTED_LINE = 'Are you free to meet Tuesday?';

// An INTERLEAVED reply: fresh answers sit BELOW quoted questions, so there is no
// single trailing quoted block — nothing should fold, everything stays visible.
const INTERLEAVED = [
	'> Question one?',
	'Answer one.',
	'',
	'> Question two?',
	'Answer two.'
].join('\n');

test('top-posted plaintext: shows ··· toggle and hides quoted lines until clicked', async ({
	page
}) => {
	const errs = collectPageErrors(page);
	await mockThread(page, [msg({ id: 'm1', body_text: TOP_POSTED })]);
	await page.goto(`/thread/${THREAD_ID}`, { waitUntil: 'networkidle' });

	// The single message is the last one → expanded by default.
	await expect(page.getByText(FRESH_LINE)).toBeVisible();

	// The quoted tail is folded: its text is not present until the toggle is used.
	await expect(page.getByText(QUOTED_LINE)).toHaveCount(0);

	const toggle = page.getByRole('button', { name: 'Show quoted text' });
	await expect(toggle).toBeVisible();
	await toggle.click();

	// Now the quoted line is revealed and the toggle flips its label.
	await expect(page.getByText(QUOTED_LINE)).toBeVisible();
	await expect(page.getByRole('button', { name: 'Hide quoted text' })).toBeVisible();

	errs.assertNoErrors('top-posted fold');
});

test('interleaved plaintext: no toggle, all content visible', async ({ page }) => {
	const errs = collectPageErrors(page);
	await mockThread(page, [msg({ id: 'm1', body_text: INTERLEAVED })]);
	await page.goto(`/thread/${THREAD_ID}`, { waitUntil: 'networkidle' });

	// Every line — quoted and fresh — is visible with no fold.
	await expect(page.getByText('Answer one.')).toBeVisible();
	await expect(page.getByText('Question two?')).toBeVisible();
	await expect(page.getByText('Answer two.')).toBeVisible();

	// No quoted-text toggle exists.
	await expect(page.getByRole('button', { name: /quoted text/i })).toHaveCount(0);

	errs.assertNoErrors('interleaved no fold');
});

// A realistic top-posted HTML reply: fresh content, then a gmail_quote with an
// attribution div AND a multi-paragraph blockquote — several text nodes inside
// the quote container (the case a naive "walk past the boundary" check breaks).
const HTML_TOP_POSTED = [
	'<div dir="ltr"><p>Sounds good, see you Tuesday.</p></div>',
	'<div class="gmail_quote">',
	'<div class="gmail_attr">On Mon, 1 Jan 2024, Alice wrote:</div>',
	'<blockquote type="cite" style="border-left:1px solid #ccc;padding-left:1ex">',
	'<p>Are you free to meet Tuesday?</p>',
	'<p>We could also do Wednesday morning.</p>',
	'<p>— Alice</p>',
	'</blockquote>',
	'</div>'
].join('');

// Interleaved HTML: substantive fresh text FOLLOWS the quoted blocks, so there
// is no trailing tail and nothing may fold.
const HTML_INTERLEAVED = [
	'<p>Two answers inline:</p>',
	'<blockquote type="cite"><p>Are you free Tuesday?</p></blockquote>',
	'<p>Tuesday works.</p>',
	'<blockquote type="cite"><p>And can you bring the slides?</p></blockquote>',
	'<p>Yes, bringing the slides.</p>'
].join('');

test('top-posted HTML: quoted container hidden in the iframe, ··· toggle reveals it', async ({
	page
}) => {
	const errs = collectPageErrors(page);
	await mockThread(page, [msg({ id: 'm1', body_html: HTML_TOP_POSTED })]);
	await page.goto(`/thread/${THREAD_ID}`, { waitUntil: 'networkidle' });

	// The body renders inside the sandboxed EmailFrame iframe.
	const frame = page.frameLocator('iframe[title="Email message"]');
	await expect(frame.getByText('Sounds good, see you Tuesday.')).toBeVisible();

	// The whole quoted tail (attribution + multi-paragraph blockquote) is folded.
	await expect(frame.getByText('Are you free to meet Tuesday?')).toBeHidden();
	await expect(frame.getByText('We could also do Wednesday morning.')).toBeHidden();

	// The Svelte-layer toggle reveals it, and the auto-sized iframe grows to fit.
	const toggle = page.getByRole('button', { name: 'Show quoted text' });
	await expect(toggle).toBeVisible();
	const heightBefore = (await page.locator('iframe[title="Email message"]').boundingBox())!.height;
	await toggle.click();
	await expect(frame.getByText('Are you free to meet Tuesday?')).toBeVisible();
	await expect(frame.getByText('We could also do Wednesday morning.')).toBeVisible();
	await expect(page.getByRole('button', { name: 'Hide quoted text' })).toBeVisible();
	await expect
		.poll(async () => (await page.locator('iframe[title="Email message"]').boundingBox())!.height)
		.toBeGreaterThan(heightBefore);

	errs.assertNoErrors('html top-posted fold');
});

test('interleaved HTML: no toggle, quoted and fresh content all visible', async ({ page }) => {
	const errs = collectPageErrors(page);
	await mockThread(page, [msg({ id: 'm1', body_html: HTML_INTERLEAVED })]);
	await page.goto(`/thread/${THREAD_ID}`, { waitUntil: 'networkidle' });

	const frame = page.frameLocator('iframe[title="Email message"]');
	await expect(frame.getByText('Are you free Tuesday?')).toBeVisible();
	await expect(frame.getByText('Tuesday works.')).toBeVisible();
	await expect(frame.getByText('And can you bring the slides?')).toBeVisible();
	await expect(frame.getByText('Yes, bringing the slides.')).toBeVisible();

	// No quoted-text toggle exists.
	await expect(page.getByRole('button', { name: /quoted text/i })).toHaveCount(0);

	errs.assertNoErrors('html interleaved no fold');
});

test('android email links dispatch through native external navigation', async ({
	page,
	viewport
}) => {
	test.skip((viewport?.width ?? 9999) >= 768, 'native link coverage only needs one viewport');
	await installMockAndroidRuntime(page);
	await mockThread(page, [
		msg({
			id: 'm1',
			tags: ['inbox', 'unread'],
			body_html: '<p><a href="https://example.com/invite">Open invitation</a></p>'
		}),
		msg({ id: 'm2', body_text: 'Map details: https://maps.google.com/?q=London' })
	]);
	await page.goto(`/thread/${THREAD_ID}`, { waitUntil: 'networkidle' });

	// Both an iframe HTML link and a linkified plaintext URL must bypass WebView
	// navigation and explicitly ask the Android native shell to open them.
	const frame = page.frameLocator('iframe[title="Email message"]');
	await frame.getByRole('link', { name: 'Open invitation' }).click();
	const mapLink = page.getByRole('link', { name: 'https://maps.google.com/?q=London' });
	await expect(mapLink).toBeVisible();
	await mapLink.click();

	await expect
		.poll(() =>
			page.evaluate(() =>
				(
					window as unknown as {
						__nativeCalls: Array<{
							pluginName: string;
							methodName: string;
							options?: { url?: string };
						}>;
					}
				).__nativeCalls
					.filter(
						(call) =>
							call.pluginName === 'ExternalNavigation' && call.methodName === 'open'
					)
					.map((call) => call.options?.url)
			)
		)
		.toEqual(['https://example.com/invite', 'https://maps.google.com/?q=London']);
	await expect(page).toHaveURL(new RegExp(`/thread/${THREAD_ID}$`));
});

test('multi-message thread: collapsed cards render and a click expands one', async ({ page }) => {
	const errs = collectPageErrors(page);
	// Three messages, all read → only the LAST is expanded by default; the first
	// two render collapsed (single header row + preview).
	await mockThread(page, [
		msg({ id: 'm1', tags: ['inbox'], body_text: 'First message body about apples.' }),
		msg({ id: 'm2', tags: ['inbox'], body_text: 'Second message body about oranges.' }),
		msg({ id: 'm3', tags: ['inbox'], body_text: 'Third message body about pears.' })
	]);
	await page.goto(`/thread/${THREAD_ID}`, { waitUntil: 'networkidle' });

	// Last message expanded: its full body is visible.
	await expect(page.getByText('Third message body about pears.')).toBeVisible();

	// First message collapsed: its expand control is present and its full body is
	// NOT rendered yet (only a truncated preview lives in the collapsed row).
	const expandFirst = page.getByRole('button', { name: 'Expand message' }).first();
	await expect(expandFirst).toBeVisible();

	// Click to expand the first collapsed card; its body becomes visible.
	await expandFirst.click();
	await expect(page.getByText('First message body about apples.')).toBeVisible();

	errs.assertNoErrors('multi-message expand');
});

test('mobile can reply to or forward an individually selected older message', async ({
	page,
	viewport
}) => {
	test.skip((viewport?.width ?? 9999) >= 768, 'mobile per-message action coverage');
	const original = msg({
		id: 'original-message',
		timestamp: 1_700_000_000,
		from: 'Original Sender <original@example.com>',
		body_text: 'This is the original message.'
	});
	await mockThread(page, [
		original,
		msg({
			id: 'later-reply',
			timestamp: 1_700_000_100,
			from: 'Later Sender <later@example.com>',
			body_text: 'This reply came later.'
		})
	]);
	await page.route('**/api/message/original-message', async (route) => {
		await route.fulfill({ json: original });
	});

	await page.goto(`/thread/${THREAD_ID}`, { waitUntil: 'networkidle' });
	const originalCard = page.locator('[data-message-id="original-message"]');
	await originalCard.getByRole('button', { name: 'Expand message' }).click();

	await expect(originalCard.getByRole('button', { name: 'Reply', exact: true })).toBeVisible();
	await expect(originalCard.getByRole('button', { name: 'Reply all', exact: true })).toBeVisible();
	await expect(originalCard.getByRole('button', { name: 'Forward', exact: true })).toBeVisible();

	await originalCard.getByRole('button', { name: 'Forward', exact: true }).click();
	await expect(page).toHaveURL('/compose?forward=original-message');
	const forwardSource = page.locator('[data-forward-source]:visible');
	await expect(forwardSource).toContainText('Forwarding only this message from Original Sender');
	await expect(forwardSource).toContainText('Later replies in the thread are not included.');
});
