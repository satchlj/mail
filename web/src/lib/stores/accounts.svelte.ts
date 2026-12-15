// Runtime account model. The app is instance-agnostic: the set of accounts —
// their tags, kinds, labels and addresses — is data fetched once from
// GET /api/config at startup, NOT a compile-time union. The same build serves
// multiple accounts across Gmail and IMAP.
//
// Everything account-shaped in the UI (Sidebar / SearchBar segmented controls,
// the compose from-picker, archive/trash undo semantics, the "via" line) reads
// from this store.

import { api, ApiError } from '#lib/api.ts';
import type { AccountMeta, Settings } from '#lib/types.ts';

class AccountsStore {
	#loadPromise: Promise<void> | null = null;
	#settingsPromise: Promise<void> | null = null;
	/** Accounts in server declaration order (drives display order). */
	list = $state<AccountMeta[]>([]);
	/** Instance name (e.g. "alice", "work"); '' until /api/config resolves. */
	instance = $state('');
	/** True once /api/config has loaded successfully. */
	loaded = $state(false);
	loading = $state(false);
	error = $state('');
	/**
	 * Default send-from account NAME from GET /api/settings; `null` = fall back
	 * to the first account. Read by the composer to seed a fresh message's from.
	 */
	defaultFrom = $state<string | null>(null);

	/** Account tags in display order — the instance-agnostic ACCOUNT_ORDER. */
	get tags(): string[] {
		return this.list.map((a) => a.tag);
	}

	/** Look up an account by its notmuch tag. */
	byTag(tag: string): AccountMeta | undefined {
		return this.list.find((a) => a.tag === tag);
	}

	/** Look up an account by its name (the /api/queries + config key). */
	byName(name: string): AccountMeta | undefined {
		return this.list.find((a) => a.name === name);
	}

	/** The first configured account (compose default, fallbacks). */
	get first(): AccountMeta | undefined {
		return this.list[0];
	}

	/** Set of every own send-from address across all accounts, lowercased. */
	get ownAddresses(): Set<string> {
		const s = new Set<string>();
		for (const a of this.list) if (a.address) s.add(a.address.toLowerCase());
		return s;
	}

	/**
	 * The account that delivered a message, matched by its tags. A message can
	 * carry more than one account tag (rare); the first in display order wins.
	 */
	forMessage(tags: string[]): AccountMeta | undefined {
		for (const a of this.list) if (tags.includes(a.tag)) return a;
		return undefined;
	}

	/** Is `value` a valid account filter — the 'all' sentinel or a known tag? */
	isFilter(value: string | null): value is string {
		return value === 'all' || (!!value && this.list.some((a) => a.tag === value));
	}

	/**
	 * Merge a settings payload into the runtime model: adopt the default
	 * send-from, and patch the editable labels / display names onto the
	 * config-derived metas in place. Called at boot (loadSettings) and after a
	 * save on the settings page, so the sidebar chips (short_label), compose
	 * labels and default-from update without a second /api/config round-trip.
	 */
	applySettings(s: Settings): void {
		this.defaultFrom = s.default_from;
		const byName = new Map(s.accounts.map((a) => [a.name, a]));
		this.list = this.list.map((a) => {
			const u = byName.get(a.name);
			return u
				? { ...a, label: u.label, short_label: u.short_label, display_name: u.display_name }
				: a;
		});
	}

	/** Load the default-from + editable labels. Non-fatal; safe to call at boot. */
	async loadSettings(): Promise<void> {
		if (this.#settingsPromise) return this.#settingsPromise;
		this.#settingsPromise = (async () => {
			try {
				this.applySettings(await api.settings());
			} catch {
				this.#settingsPromise = null;
				// Non-fatal: an un-migrated server without /api/settings leaves the
				// default-from null (compose falls back to last-used / first account).
			}
		})();
		return this.#settingsPromise;
	}

	/** Load the account model. Idempotent; safe to call once at app start. */
	async load(): Promise<void> {
		if (this.#loadPromise) return this.#loadPromise;
		this.loading = true;
		this.error = '';
		this.#loadPromise = (async () => {
			try {
				const cfg = await api.config();
				this.list = cfg.accounts;
				this.instance = cfg.instance;
				this.loaded = true;
			} catch (error) {
				this.#loadPromise = null;
				const status = error instanceof ApiError && error.status > 0
					? ` (HTTP ${error.status})` : '';
				const reason = error instanceof Error ? error.message : 'Unknown error';
				this.error = `Could not load your From accounts${status}: ${reason}`;
			} finally {
				this.loading = false;
			}
		})();
		return this.#loadPromise;
	}
	/** Clear all cached account state (used on sign-out or server switch). */
	reset(): void {
		this.#loadPromise = null;
		this.#settingsPromise = null;
		this.list = [];
		this.instance = '';
		this.loaded = false;
		this.loading = false;
		this.error = '';
		this.defaultFrom = null;
	}
}

export const accounts = new AccountsStore();
