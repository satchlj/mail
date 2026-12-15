import { test, expect } from '@playwright/test';
import { installMockAndroidRuntime } from './helpers';

const config = {
	instance: 'test',
	accounts: ['personal', 'work'].map((name) => ({
		name, tag: name, kind: 'lieer', label: name, short_label: name,
		address: `${name}@example.com`
	}))
};

test('Android composer keeps text and recovers its From picker after account loading fails', async ({ page }) => {
	await installMockAndroidRuntime(page);
	let available = false;
	let sends = 0;
	let submitted = '';
	await page.route('**/api/config', (route) => available
		? route.fulfill({ json: config })
		: route.fulfill({ status: 503, json: { detail: 'Temporarily unavailable' } }));
	await page.route('**/api/settings', (route) => route.fulfill({
		json: { default_from: 'personal', accounts: [] }
	}));
	await page.route('**/api/send', (route) => {
		sends++;
		submitted = route.request().postData() ?? '';
		return route.fulfill({ status: 422, json: { detail: 'Missing account' } });
	});
	await page.goto('/compose', { waitUntil: 'networkidle' });
	await expect(page.getByRole('status').filter({ hasText: 'Could not load your From accounts' }).filter({ visible: true }))
		.toContainText('HTTP 503): Temporarily unavailable');
	await page.locator('[aria-label="To"]:visible').fill('friend@example.com');
	await page.locator('[aria-label="Message body"]:visible').fill('Keep this message.');
	await page.getByRole('button', { name: 'Send', exact: true }).click();
	await expect(page).toHaveURL(/\/compose$/);
	expect(sends).toBe(0);
	await expect(page.getByText('Choose a From account before sending.')).toBeVisible();
	available = true;
	await page.getByRole('button', { name: 'Retry loading accounts' }).click();
	const picker = page.locator('[aria-label="From account"]:visible, #compose-from:visible');
	await expect(picker).toContainText('personal@example.com');
	await picker.click();
	await page.getByRole('option', { name: /work@example.com/ }).click();
	await expect(picker).toContainText('work@example.com');
	await expect(page.locator('[aria-label="Message body"]:visible')).toHaveValue('Keep this message.');
	await page.getByRole('button', { name: 'Send', exact: true }).click();
	await expect.poll(() => sends).toBe(1);
	expect(submitted).toContain('work');
	expect(submitted).toContain('Keep this message.');
});
