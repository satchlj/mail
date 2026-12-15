import assert from 'node:assert/strict';
import { describe, it } from 'node:test';
import { collectRecipients, joinAddresses, quoteText, stripPrefix } from '../compose-helpers.ts';

describe('compose-helpers', () => {
	it('strips stacked reply/forward prefixes case-insensitively', () => {
		const rePrefix = /^re:\s*/i;
		assert.equal(stripPrefix('Re: RE: re: Hello', rePrefix), 'Hello');
		assert.equal(stripPrefix('No prefix', rePrefix), 'No prefix');
	});

	it('quotes non-empty lines with "> " and blank lines with ">"', () => {
		assert.equal(quoteText('line 1\n\nline 2'), '> line 1\n>\n> line 2');
	});

	it('quotes display names containing RFC-5322 specials when joining addresses', () => {
		assert.equal(
			joinAddresses([
				{ name: 'Alice Smith', email: 'alice@example.com' },
				{ name: 'Doe, Jane', email: 'jane@example.com' },
				{ name: 'Bob "The Builder" \\ Co', email: 'bob@example.com' },
				{ name: 'plain@example.com', email: 'plain@example.com' },
				{ name: '', email: 'bare@example.com' }
			]),
			'Alice Smith <alice@example.com>, "Doe, Jane" <jane@example.com>, "Bob \\"The Builder\\" \\\\ Co" <bob@example.com>, plain@example.com, bare@example.com'
		);
	});

	it('collects unique recipients while excluding own addresses case-insensitively', () => {
		const own = new Set(['me@example.com', 'alias@example.com']);
		const got = collectRecipients(
			[
				'Me <ME@example.com>, "Doe, Jane" <jane@example.com>',
				null,
				undefined,
				'Jane Duplicate <JANE@example.com>, bob@example.com, alias@example.com'
			],
			own
		);
		assert.deepEqual(got, [
			{ name: 'Doe, Jane', email: 'jane@example.com' },
			{ name: 'bob@example.com', email: 'bob@example.com' }
		]);
	});
});
