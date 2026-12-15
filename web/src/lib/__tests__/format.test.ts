import assert from 'node:assert/strict';
import { describe, it } from 'node:test';
import {
	formatSize,
	listTime,
	messageTime,
	parseAddress,
	parseAddressList,
	splitAddresses
} from '../format.ts';

describe('format helpers', () => {
	it('parses single RFC-5322-like addresses', () => {
		assert.deepEqual(parseAddress('Alice <alice@example.com>'), {
			name: 'Alice',
			email: 'alice@example.com'
		});
		assert.deepEqual(parseAddress('"Doe, Jane" <jane@example.com>'), {
			name: 'Doe, Jane',
			email: 'jane@example.com'
		});
		assert.deepEqual(parseAddress('bob@example.com'), {
			name: 'bob@example.com',
			email: 'bob@example.com'
		});
		assert.deepEqual(parseAddress('<bare@example.com>'), {
			name: 'bare@example.com',
			email: 'bare@example.com'
		});
		assert.deepEqual(parseAddress(null), { name: '', email: '' });
	});

	it('splits address lists without breaking commas inside quotes or angle brackets', () => {
		assert.deepEqual(splitAddresses('"Doe, Jane" <jane@example.com>, bob@example.com'), [
			'"Doe, Jane" <jane@example.com>',
			'bob@example.com'
		]);
		assert.deepEqual(parseAddressList('"Doe, Jane" <jane@example.com>, bob@example.com'), [
			{ name: 'Doe, Jane', email: 'jane@example.com' },
			{ name: 'bob@example.com', email: 'bob@example.com' }
		]);
	});

	it('formats byte counts safely', () => {
		assert.equal(formatSize(null), '');
		assert.equal(formatSize(-1), '');
		assert.equal(formatSize(0), '0 B');
		assert.equal(formatSize(512), '512 B');
		assert.equal(formatSize(1536), '1.5 KB');
		assert.equal(formatSize(2 * 1024 * 1024), '2 MB');
	});

	it('shows time of day for same-day emails and includes time in messageTime', () => {
		const now = new Date(2026, 11, 14, 20, 0, 0); // Dec 14, 2026 8:00 PM local
		const sameDay = Math.floor(new Date(2026, 11, 14, 19, 25, 0).getTime() / 1000);
		const earlierThisYear = Math.floor(new Date(2026, 10, 3, 9, 5, 0).getTime() / 1000);
		const lastYear = Math.floor(new Date(2025, 6, 4, 14, 30, 0).getTime() / 1000);

		const sameDayList = listTime(sameDay, now);
		assert.match(sameDayList, /25/);
		assert.doesNotMatch(sameDayList, /Dec/i);
		assert.equal(messageTime(sameDay, now), sameDayList);

		const earlierList = listTime(earlierThisYear, now);
		assert.match(earlierList, /3/);
		assert.doesNotMatch(earlierList, /2026/);
		const earlierMsg = messageTime(earlierThisYear, now);
		assert.match(earlierMsg, /3/);
		assert.match(earlierMsg, /05/);

		const oldList = listTime(lastYear, now);
		assert.match(oldList, /2025/);
		const oldMsg = messageTime(lastYear, now);
		assert.match(oldMsg, /2025/);
		assert.match(oldMsg, /30/);

		assert.equal(listTime(0, now), '');
		assert.equal(messageTime(0, now), '');
	});
});
