import { test, expect, type Page } from '@playwright/test';
import { collectPageErrors } from './helpers';

function visible(page: Page, selector: string) {
	return page.locator(`${selector}:visible`).first();
}

test('send returns to the inbox immediately and reports a background failure', async ({ page }) => {
	const errs = collectPageErrors(page);
	await page.route('**/api/send', async (route) => {
		await new Promise((resolve) => setTimeout(resolve, 1_200));
		await route.fulfill({
			status: 502,
			contentType: 'application/json',
			body: JSON.stringify({ detail: 'Test SMTP failure' })
		});
	});

	await page.goto('/compose', { waitUntil: 'networkidle' });
	await visible(page, '[aria-label="To"]').fill('alice@example.com');
	await visible(page, '[placeholder="Subject"]').fill('Background send test');
	await visible(page, '[aria-label="Message body"]').fill('Hello from the background.');

	await page.getByRole('button', { name: 'Send', exact: true }).click();

	// The mocked request is still sleeping, but the composer is already gone.
	await expect(page).toHaveURL('/');
	await expect(page.getByText('Message not sent')).toBeVisible();
	await expect(page.getByRole('button', { name: 'Retry' })).toBeVisible();

	errs.assertNoErrors('background send failure');
});

test('reply quotes only the selected message fresh text in the outgoing body', async ({ page }) => {
	const errs = collectPageErrors(page);
	const selectedBody = [
		'Thanks, the latest plan works for me.',
		'',
		'On Mon, 1 Jan 2024, Bob wrote:',
		'> Here is a much older question that is already in the thread.'
	].join('\n');

	await page.route('**/api/message/**', async (route) => {
		await route.fulfill({
			json: {
				id: 'selected-message',
				timestamp: 1_704_106_800,
				tags: [],
				from: 'Alice <alice@example.com>',
				to: 'me@example.com',
				cc: null,
				subject: 'Project plan',
				date: 'Mon, 1 Jan 2024 10:00:00 +0000',
				attachments: [],
				body_html: null,
				body_text: selectedBody,
				depth: 1
			}
		});
	});

	let submitted = '';
	await page.route('**/api/send', async (route) => {
		submitted = route.request().postData() ?? '';
		await route.fulfill({ json: { ok: true, message_id: '<sent@example.com>' } });
	});

	await page.goto('/compose?reply=selected-message', { waitUntil: 'networkidle' });
	await expect(
		page.locator('button:visible').filter({ hasText: 'Show quoted message' }).first()
	).toBeVisible();
	await expect(page.getByRole('button', { name: 'Edit quoted message' })).toBeVisible();

	// The compact default can be promoted into the textarea for an interleaved
	// response. It disappears as a separate block so it cannot be sent twice.
	await page.getByRole('button', { name: 'Edit quoted message' }).click();
	const body = visible(page, '[aria-label="Message body"]');
	const editableQuote = await body.inputValue();
	expect(editableQuote).toContain('Thanks, the latest plan works for me.');
	expect(editableQuote).not.toContain('much older question');
	await expect(page.getByRole('button', { name: 'Edit quoted message' })).toHaveCount(0);
	await body.fill(`My new reply.\n\n${editableQuote}`);
	await page.getByRole('button', { name: 'Send', exact: true }).click();
	await expect(page).toHaveURL('/');
	await expect.poll(() => submitted).not.toBe('');
	// Success is silent: the "Sending…" toast just goes away, and nothing may
	// appear at the top of the screen where it used to cover the search bar.
	await expect(page.locator('[data-sonner-toast]')).toHaveCount(0);

	expect(submitted).toContain('My new reply.');
	expect(submitted).toContain('Thanks, the latest plan works for me.');
	expect(submitted).not.toContain('much older question');

	errs.assertNoErrors('single-message reply quote');
});

test('reply waits for account metadata and targets one recipient when the newest message is mine', async ({ page }) => {
	const errs = collectPageErrors(page);
	await page.route('**/api/config', async (route) => {
		// Reproduce a fresh app start where the message request wins the race.
		await new Promise((resolve) => setTimeout(resolve, 250));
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
	});
	await page.route('**/api/message/mine-in-thread', async (route) => {
		await route.fulfill({
			json: {
				id: 'mine-in-thread',
				timestamp: 1_704_106_800,
				tags: ['account-personal', 'sent'],
				from: 'Me <me@example.com>',
				to: 'Alice <alice@example.com>, Bob <bob@example.com>',
				cc: null,
				subject: 'Project plan',
				date: 'Mon, 1 Jan 2024 10:00:00 +0000',
				attachments: [],
				body_html: null,
				body_text: 'Following up.',
				depth: 1
			}
		});
	});

	// Plain Reply to my own message goes to one person, never everyone.
	await page.goto('/compose?reply=mine-in-thread');
	await expect(visible(page, '[aria-label="To"]')).toHaveValue('Alice <alice@example.com>');

	// Reply all still addresses every recipient.
	await page.goto('/compose?reply=mine-in-thread&all=1');
	await expect(visible(page, '[aria-label="To"]')).toHaveValue(
		'Alice <alice@example.com>, Bob <bob@example.com>'
	);
	errs.assertNoErrors('reply to own latest message');
});

test('reply honors Reply-To instead of From', async ({ page }) => {
	await page.route('**/api/message/list-reply', async (route) => {
		await route.fulfill({
			json: {
				id: 'list-reply',
				timestamp: 1_704_106_800,
				tags: [],
				from: 'Announcements <announce@example.com>',
				reply_to: 'Discussion <discussion@example.com>',
				to: 'me@example.com',
				cc: null,
				subject: 'News',
				date: 'Mon, 1 Jan 2024 10:00:00 +0000',
				attachments: [],
				body_html: null,
				body_text: 'Latest news.',
				depth: 0
			}
		});
	});

	await page.goto('/compose?reply=list-reply');
	await expect(visible(page, '[aria-label="To"]')).toHaveValue(
		'Discussion <discussion@example.com>'
	);
});

test('reply keeps a comma in the sender name from becoming an invalid recipient', async ({
	page
}) => {
	await page.route('**/api/message/comma-name', async (route) => {
		await route.fulfill({
			json: {
				id: 'comma-name',
				timestamp: 1_704_106_800,
				tags: [],
				from: '"Doe, Jane" <jdoe@university.example>',
				to: 'me@example.com',
				cc: null,
				subject: 'Hello! and a new student club',
				date: 'Mon, 1 Jan 2024 10:00:00 +0000',
				attachments: [],
				body_html: null,
				body_text: 'Would you like to meet?',
				depth: 0
			}
		});
	});

	let submittedTo = '';
	await page.route('**/api/send', async (route) => {
		const body = await route.request().postDataBuffer();
		const contentType = route.request().headers()['content-type'];
		const form = await new Response(body, { headers: { 'content-type': contentType } }).formData();
		submittedTo = String(form.get('to'));
		await route.fulfill({ json: { ok: true, message_id: '<sent@example.com>' } });
	});

	await page.goto('/compose?reply=comma-name');
	await expect(visible(page, '[aria-label="To"]')).toHaveValue(
		'"Doe, Jane" <jdoe@university.example>'
	);
	await visible(page, '[aria-label="Message body"]').fill('Coffee sounds great.');
	await page.getByRole('button', { name: 'Send', exact: true }).click();

	await expect(page).toHaveURL('/');
	await expect.poll(() => submittedTo).toBe('jdoe@university.example');
	await expect(page.getByText('Some "To" addresses look invalid.')).toHaveCount(0);
});

test('mailto compose parameters prefill the shared composer', async ({ page }) => {
	await page.goto(
		'/compose?to=alice%40example.com&cc=bob%40example.com&bcc=quiet%40example.com&subject=Hello&body=Line+one%0ALine+two',
		{ waitUntil: 'networkidle' }
	);

	await expect(visible(page, '[aria-label="To"]')).toHaveValue('alice@example.com');
	await expect(visible(page, '[aria-label="Cc"]')).toHaveValue('bob@example.com');
	await expect(visible(page, '[aria-label="Bcc"]')).toHaveValue('quiet@example.com');
	await expect(visible(page, '[placeholder="Subject"]')).toHaveValue('Hello');
	await expect(visible(page, '[aria-label="Message body"]')).toHaveValue('Line one\nLine two');
});
