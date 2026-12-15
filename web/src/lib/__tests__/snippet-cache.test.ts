import assert from 'node:assert/strict';
import { describe, it } from 'node:test';
import { SnippetCache } from '../stores/snippet-cache.ts';

describe('SnippetCache', () => {
	it('tracks in-flight thread timestamps and unmarks matching keys only', () => {
		const cache = new SnippetCache(4);
		assert.equal(cache.has('t1', 100), false);

		cache.markInFlight('t1', 100);
		assert.equal(cache.has('t1', 100), true);
		assert.equal(cache.has('t1', 200), false);

		// Unmarking a stale timestamp must not erase a newer timestamp.
		cache.markInFlight('t1', 200);
		cache.unmark('t1', 100);
		assert.equal(cache.has('t1', 200), true);

		cache.unmark('t1', 200);
		assert.equal(cache.has('t1', 200), false);
	});

	it('evicts the least-recently-inserted entries once over capacity', () => {
		const cache = new SnippetCache(2);
		cache.markInFlight('t1', 1);
		cache.markInFlight('t2', 2);
		cache.markInFlight('t3', 3);

		let record = cache.putMany({ t1: 'first', t2: 'second' });
		assert.deepEqual(record, { t1: 'first', t2: 'second' });

		// Touching t1 moves it ahead of t2 in insertion/LRU order.
		cache.putMany({ t1: 'first-updated' });
		record = cache.putMany({ t3: 'third' });

		assert.deepEqual(record, { t1: 'first-updated', t3: 'third' });
		assert.equal(cache.has('t2', 2), false);
		assert.equal(cache.has('t1', 1), true);
		assert.equal(cache.has('t3', 3), true);
	});

	it('clears both snippets and in-flight markers', () => {
		const cache = new SnippetCache(4);
		cache.markInFlight('t1', 10);
		cache.putMany({ t1: 'hello' });

		assert.deepEqual(cache.clear(), {});
		assert.equal(cache.has('t1', 10), false);
	});
});
