// Persistent state for the search omnibar: recent queries and saved searches.
// Runes-based reactive singleton (export `searchStore`); values are mirrored to
// localStorage under the exact keys the spec pins:
//   - `mail.recent-searches`  → string[]              (last submitted queries)
//   - `mail.saved-searches`   → {name, query}[]       (named saved searches)
// Reads are lazy/SSR-safe (the app runs `ssr=false`, but guard anyway so this
// module is import-safe in any context).

const RECENT_KEY = 'mail.recent-searches';
const SAVED_KEY = 'mail.saved-searches';
const RECENT_MAX = 10;

export interface SavedSearch {
	name: string;
	query: string;
}

function hasStorage(): boolean {
	try {
		return typeof localStorage !== 'undefined' && localStorage !== null;
	} catch {
		return false;
	}
}

/** Parse a JSON array from localStorage, tolerating absent/corrupt values. */
function readJson<T>(key: string, validate: (v: unknown) => v is T[]): T[] {
	if (!hasStorage()) return [];
	try {
		const raw = localStorage.getItem(key);
		if (!raw) return [];
		const parsed: unknown = JSON.parse(raw);
		return validate(parsed) ? parsed : [];
	} catch {
		return [];
	}
}

function isStringArray(v: unknown): v is string[] {
	return Array.isArray(v) && v.every((x) => typeof x === 'string');
}

function isSavedArray(v: unknown): v is SavedSearch[] {
	return (
		Array.isArray(v) &&
		v.every(
			(x) =>
				!!x &&
				typeof x === 'object' &&
				typeof (x as SavedSearch).name === 'string' &&
				typeof (x as SavedSearch).query === 'string'
		)
	);
}

function writeJson(key: string, value: unknown): void {
	if (!hasStorage()) return;
	try {
		localStorage.setItem(key, JSON.stringify(value));
	} catch {
		// Quota / private-mode failures are non-fatal; state stays in memory.
	}
}

class SearchStore {
	/** Last submitted queries, most-recent-first, deduped, capped at 10. */
	recent = $state<string[]>(readJson(RECENT_KEY, isStringArray));
	/** Named saved searches, most-recently-saved first. */
	saved = $state<SavedSearch[]>(readJson(SAVED_KEY, isSavedArray));

	/**
	 * Record a submitted query. Trims, drops empties, dedupes (case-sensitive on
	 * the raw notmuch text), moves an existing entry to the front, and caps the
	 * list at 10. Persisted immediately.
	 */
	addRecent(q: string): void {
		const query = q.trim();
		if (!query) return;
		const next = [query, ...this.recent.filter((r) => r !== query)].slice(0, RECENT_MAX);
		this.recent = next;
		writeJson(RECENT_KEY, next);
	}

	/** Clear the recent-search history. */
	clearRecent(): void {
		this.recent = [];
		writeJson(RECENT_KEY, []);
	}

	/**
	 * Save (or upsert) a named search. A blank name or query is ignored. Saving
	 * under an existing name replaces that entry's query and moves it to the
	 * front. Persisted immediately.
	 */
	save(name: string, q: string): void {
		const trimmedName = name.trim();
		const query = q.trim();
		if (!trimmedName || !query) return;
		const rest = this.saved.filter((s) => s.name !== trimmedName);
		const next = [{ name: trimmedName, query }, ...rest];
		this.saved = next;
		writeJson(SAVED_KEY, next);
	}

	/** Delete a saved search by name. Persisted immediately. */
	remove(name: string): void {
		const next = this.saved.filter((s) => s.name !== name);
		if (next.length === this.saved.length) return;
		this.saved = next;
		writeJson(SAVED_KEY, next);
	}
}

export const searchStore = new SearchStore();
