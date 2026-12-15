import assert from 'node:assert/strict';
import { describe, it } from 'node:test';
import { replyQuoteText, splitTrailingQuote } from '../quote.ts';

describe('quote folding', () => {
	it('splits a top-posted reply with an attribution line', () => {
		const body = [
			'Sounds good to me!',
			'',
			'On Mon, Dec 14, 2026, Alice wrote:',
			'> Should we ship tomorrow?',
			'> Let me know.'
		].join('\n');

		const split = splitTrailingQuote(body);
		assert.deepEqual(split, {
			main: 'Sounds good to me!',
			quoted: 'On Mon, Dec 14, 2026, Alice wrote:\n> Should we ship tomorrow?\n> Let me know.'
		});
		assert.equal(replyQuoteText(body), 'Sounds good to me!');
	});

	it('pulls in Outlook-style header blocks above the quoted text', () => {
		const body = [
			'Confirmed.',
			'',
			'-----Original Message-----',
			'From: Alice <alice@example.com>',
			'Sent: Monday, December 14, 2026',
			'> Original body'
		].join('\n');

		const split = splitTrailingQuote(body);
		assert.equal(split?.main, 'Confirmed.');
		assert.match(split?.quoted ?? '', /^-----Original Message-----/);
	});

	it('does not fold interleaved replies', () => {
		const body = [
			'> First question?',
			'Answer to first.',
			'',
			'> Second question?',
			'Answer to second.'
		].join('\n');

		assert.equal(splitTrailingQuote(body), null);
		assert.equal(replyQuoteText(body), body);
	});

	it('does not fold an all-quoted message with no fresh text above', () => {
		const body = ['On Mon, Alice wrote:', '> Only quoted content'].join('\n');
		assert.equal(splitTrailingQuote(body), null);
	});
});
