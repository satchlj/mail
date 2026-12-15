/**
 * Bounded LRU cache for thread preview snippets, preventing unbounded memory
 * growth over long sessions while still exposing a reactive plain record.
 */
export class SnippetCache {
	readonly #maxEntries: number;
	readonly #keys = new Map<string, string>(); // threadId -> `${threadId}:${timestamp}`
	readonly #values = new Map<string, string>(); // threadId -> snippet

	constructor(maxEntries = 1000) {
		this.#maxEntries = maxEntries;
	}

	has(threadId: string, timestamp: number): boolean {
		return this.#keys.get(threadId) === `${threadId}:${timestamp}`;
	}

	markInFlight(threadId: string, timestamp: number): void {
		this.#keys.set(threadId, `${threadId}:${timestamp}`);
	}

	unmark(threadId: string, timestamp: number): void {
		if (this.#keys.get(threadId) === `${threadId}:${timestamp}`) {
			this.#keys.delete(threadId);
		}
	}

	putMany(entries: Record<string, string>): Record<string, string> {
		for (const [id, value] of Object.entries(entries)) {
			if (this.#values.has(id)) this.#values.delete(id);
			this.#values.set(id, value);
		}
		while (this.#values.size > this.#maxEntries) {
			const oldest = this.#values.keys().next().value;
			if (oldest === undefined) break;
			this.#values.delete(oldest);
			this.#keys.delete(oldest);
		}
		return Object.fromEntries(this.#values);
	}

	clear(): Record<string, string> {
		this.#keys.clear();
		this.#values.clear();
		return {};
	}
}
