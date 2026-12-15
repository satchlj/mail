// Central mail store: list view state (synced to the URL), thread pagination,
// health, and background polling. URL is the single source of truth for
// {folder, account, q}; setView writes the URL and the reactive page read
// recomputes everything and reloads.

import { toast } from '#lib/toast.ts';
import { goto } from '$app/navigation';
import { page } from '$app/state';
import { api, ApiError, openRevisionStream } from '#lib/api.ts';
import { accounts } from '#lib/stores/accounts.svelte.ts';
import { connection } from '#lib/stores/connection.svelte.ts';
import { SnippetCache } from '#lib/stores/snippet-cache.ts';
import type {
	AccountFilter,
	Folder,
	Health,
	QueryPresets,
	ThreadSummary
} from '#lib/types.ts';
import { FOLDER_ORDER } from '#lib/types.ts';

const PAGE_SIZE = 50;
const REVISION_POLL_MS = 15_000;
const HEALTH_POLL_MS = 30_000;
/** Health re-check cadence while the mail server can't be reached. */
const CONNECTION_RETRY_MS = 10_000;
/** Revision check cadence while a manual sync runs, so each account's mail shows as it lands. */
const SYNC_REVISION_POLL_MS = 750;

const DEFAULT_FOLDER: Folder = 'inbox';
const DEFAULT_ACCOUNT: AccountFilter = 'all';

export interface UnreadPatch {
	thread: string;
	unread: boolean;
}

export interface ArchivePatch {
	thread: ThreadSummary;
	index: number;
	viewUnreadDelta: number;
	inboxUnreadDelta: number;
}

function isFolder(v: string | null): v is Folder {
	return !!v && (FOLDER_ORDER as string[]).includes(v);
}

function isAccountFilter(v: string | null): v is AccountFilter {
	// 'all' is always valid; a specific tag is valid once the runtime account
	// list has loaded and contains it. Before load, an unknown tag falls back to
	// DEFAULT_ACCOUNT ('all') — the unified view — which is always safe.
	if (v === 'all') return true;
	return !!v && accounts.list.some((a) => a.tag === v);
}

/** Fallback folder presets, used only until GET /api/queries resolves. */
const FALLBACK_PRESETS: QueryPresets['unified'] = {
	inbox: 'tag:inbox',
	unread: 'tag:unread',
	flagged: 'tag:flagged',
	sent: 'tag:sent',
	drafts: 'tag:draft',
	all: '*',
	spam: 'tag:spam'
};

class MailStore {
	// ---- list data ----
	threads = $state<ThreadSummary[]>([]);
	loading = $state(false);
	error = $state<string | null>(null);
	/** True when the last loadMore returned fewer than a full page. */
	exhausted = $state(false);
	/**
	 * Row snippets (preview text), keyed by thread id. Filled lazily and
	 * fire-and-forget after each page load so rows can render subject-only and
	 * fill in the snippet when it arrives. Cache is keyed by `thread:timestamp`
	 * so a thread with a new message re-fetches.
	 */
	snippets = $state<Record<string, string>>({});
	/** Bounded LRU cache of fetched snippets (`thread:timestamp`). */
	#snippetCache = new SnippetCache(1000);

	// ---- health / presets ----
	health = $state<Health | null>(null);
	presets = $state<QueryPresets | null>(null);
	/** Account/preset startup attempts have settled; fallback views are then usable. */
	ready = $state(false);
	#bootstrap: Promise<void> | null = null;
	#presetsLoad: Promise<void> | null = null;
	/**
	 * Sidebar Inbox badge: count of unread THREADS in the currently scoped Inbox.
	 * This deliberately matches the unit and account filter of the rendered list.
	 */
	unreadCount = $state<number | null>(null);
	/** Unread thread count inside the current effective query (browser title). */
	viewUnreadCount = $state<number | null>(null);
	/**
	 * Sidebar Drafts count: total saved drafts across accounts (unified `drafts`
	 * preset). The Drafts nav entry only appears when this is > 0.
	 */
	draftsCount = $state<number | null>(null);

	// ---- polling ----
	#lastRevision: number | null = null;
	#revisionTimer: ReturnType<typeof setInterval> | null = null;
	#healthTimer: ReturnType<typeof setInterval> | null = null;
	#connectionRetryTimer: ReturnType<typeof setTimeout> | null = null;
	/** The list failed because the server was unreachable; reload once it answers. */
	#listFailedOffline = false;
	#onVisibility: (() => void) | null = null;
	#revisionInFlight = false;
	/** Closes the revision stream; while it is connected, revision polling pauses. */
	#closeEvents: (() => void) | null = null;
	#eventsConnected = false;
	/** Monotonic token so a stale in-flight load can't clobber newer results. */
	#loadToken = 0;
	/** Monotonic session epoch bumped on reset() so stale snippets drop cleanly. */
	#sessionEpoch = 0;
	/** The effectiveQuery a full reload last ran against, to dedupe URL echoes. */
	#loadedQuery: string | null = null;
	/** Invalidates count requests that started before an optimistic mutation. */
	#unreadMutationVersion = 0;
	/** Suppress authoritative refreshes until all concurrent unread writes land. */
	#pendingUnreadMutations = 0;
	/**
	 * Archive intent for writes that have not settled yet. Search/revision
	 * responses can legitimately contain the old server view while an archive is
	 * in flight; these entries keep that stale data from resurrecting a row.
	 * A snooze is an archive that also carries its wake-up time.
	 */
	#pendingArchiveStates = new Map<string, { archived: boolean; snoozedUntil?: number }>();
	/**
	 * Threads with an in-flight spam / not-spam move. Either direction takes the
	 * row out of the current view (into Spam, or out of Spam into the Inbox), so
	 * stale search/revision results must not resurrect it until it settles.
	 */
	#pendingSpamMoves = new Set<string>();
	/** Coalesce identical startup/poll count requests. */
	#unreadRefresh: { key: string; promise: Promise<void> } | null = null;
	/** Bumped whenever presets load, invalidating counts from an older set. */
	#presetsVersion = 0;

	// ---- view state (derived from URL) ----
	get folder(): Folder {
		const f = page.url?.searchParams.get('folder') ?? null;
		return isFolder(f) ? f : DEFAULT_FOLDER;
	}

	get account(): AccountFilter {
		const a = page.url?.searchParams.get('account') ?? null;
		return isAccountFilter(a) ? a : DEFAULT_ACCOUNT;
	}

	get q(): string {
		return page.url?.searchParams.get('q') ?? '';
	}

	/**
	 * Full notmuch query for the current view. When `q` is present it REPLACES
	 * the folder preset; the account filter always ANDs on.
	 */
	get effectiveQuery(): string {
		const presets = this.presets?.unified ?? FALLBACK_PRESETS;
		// An older server's presets may predate a folder (e.g. `spam`); use the
		// fallback query for it rather than silently showing the Inbox.
		const base = this.q.trim()
			? this.q.trim()
			: (presets[this.folder] ?? FALLBACK_PRESETS[this.folder] ?? presets.inbox);
		return this.#scopeQuery(base);
	}

	/** The Inbox query under the same account scope as the visible list. */
	get inboxQuery(): string {
		const inbox = (this.presets?.unified ?? FALLBACK_PRESETS).inbox;
		return this.#scopeQuery(inbox);
	}

	#scopeQuery(base: string): string {
		return this.account === 'all' ? base : `(${base}) and tag:${this.account}`;
	}

	/** Human title for the current view (folder name, or "Search results"). */
	get viewTitle(): string {
		if (this.q.trim()) return 'Search results';
		return this.folder.charAt(0).toUpperCase() + this.folder.slice(1);
	}

	// ---- view mutation (writes URL) ----

	/**
	 * Update the list view. Writes the URL (single source of truth); the
	 * reactive page read then triggers a reload. Undefined fields are left
	 * unchanged; pass `q: ''` to clear a search.
	 */
	setView(
		next: { folder?: Folder; account?: AccountFilter; q?: string },
		opts: { replace?: boolean } = {}
	): void {
		const url = new URL(page.url.href);
		const params = url.searchParams;

		if (next.folder !== undefined) {
			if (next.folder === DEFAULT_FOLDER) params.delete('folder');
			else params.set('folder', next.folder);
			// Changing folder clears any active search.
			if (next.q === undefined) params.delete('q');
		}
		if (next.account !== undefined) {
			if (next.account === DEFAULT_ACCOUNT) params.delete('account');
			else params.set('account', next.account);
		}
		if (next.q !== undefined) {
			if (next.q.trim()) params.set('q', next.q.trim());
			else params.delete('q');
		}

		goto(`/?${params.toString()}`, {
			replace: opts.replace ?? false,
			reset: false
		});
	}

	// ---- data loading ----

	/**
	 * Reactive sync point: call from a component $effect. Reads effectiveQuery
	 * (a reactive derivation of the URL) and reloads the list when it changes.
	 */
	syncFromUrl(): void {
		if (!this.ready) return;
		const query = this.effectiveQuery;
		if (query !== this.#loadedQuery) {
			this.#loadedQuery = query;
			void this.#reload(query);
			void this.refreshUnreadCounts();
		}
	}

	/** Full reload for the given query (page 0). Shows loading + resets list. */
	async #reload(query: string): Promise<void> {
		const token = ++this.#loadToken;
		this.loading = true;
		this.error = null;
		try {
			const rows = await api.search(query, { limit: PAGE_SIZE, offset: 0 });
			if (token !== this.#loadToken) return; // superseded
			this.threads = this.#respectPendingArchiveStates(rows);
			this.exhausted = rows.length < PAGE_SIZE;
			this.#listFailedOffline = false;
			this.#fetchSnippets(rows);
		} catch (e) {
			if (token !== this.#loadToken) return;
			this.threads = [];
			this.exhausted = true;
			this.error = e instanceof ApiError ? e.detail : 'Failed to load mail';
			this.#listFailedOffline = e instanceof ApiError && e.connection !== null;
		} finally {
			if (token === this.#loadToken) this.loading = false;
		}
	}

	/** Append the next page. No-op while loading or exhausted. */
	async loadMore(): Promise<void> {
		if (this.loading || this.exhausted) return;
		const query = this.effectiveQuery;
		const token = this.#loadToken; // don't bump — a reload would supersede us
		this.loading = true;
		try {
			const rows = await api.search(query, {
				limit: PAGE_SIZE,
				offset: this.threads.length
			});
			if (token !== this.#loadToken) return; // a reload happened; drop these
			// Guard against dupes if the DB shifted between pages.
			const seen = new Set(this.threads.map((t) => t.thread));
			const fresh = this.#respectPendingArchiveStates(rows).filter((r) => !seen.has(r.thread));
			this.threads = [...this.threads, ...fresh];
			this.exhausted = rows.length < PAGE_SIZE;
			this.#fetchSnippets(fresh);
		} catch (e) {
			if (token !== this.#loadToken) return;
			this.error = e instanceof ApiError ? e.detail : 'Failed to load more';
		} finally {
			if (token === this.#loadToken) this.loading = false;
		}
	}

	/** True while a user-forced sync run is being awaited (spinner state). */
	syncing = $state(false);

	/**
	 * Force a real mail-sync run on the server and await its completion. The
	 * server blocks until the sync finishes and returns a per-account outcome, so
	 * the spinner reflects real work (~4–7s) instead of the old 30s revision-poll
	 * that never terminated when no new mail arrived.
	 *
	 * Surfaces per-account failures as error toasts (labelled from the account
	 * model), a single info toast when the daemon was already syncing, and one
	 * error toast if the request itself fails. Always ends with a silent refresh
	 * + health poll so the view reflects whatever landed.
	 *
	 * The sync indexes each account as soon as that account is done (Gmail
	 * first, after ~3s, of a ~9s run), so while it runs the revision is checked
	 * every SYNC_REVISION_POLL_MS and the view refreshes as soon as it changes.
	 */
	async forceSync(): Promise<void> {
		if (this.syncing) return;
		this.syncing = true;
		const watch = setInterval(() => void this.#pollRevision(), SYNC_REVISION_POLL_MS);
		try {
			const result = await api.sync();
			for (const [name, r] of Object.entries(result.results)) {
				if (r.attempted && r.exit !== 0 && r.exit !== null) {
					const label = accounts.byName(name)?.label ?? name;
					toast.error(`Sync failed for ${label}`);
				}
			}
		} catch {
			toast.error('Sync failed');
		} finally {
			clearInterval(watch);
			this.syncing = false;
		}
		await this.refresh({ silent: true });
		await this.#pollHealth();
	}

	/**
	 * Re-fetch the current view from offset 0, keeping the current row count.
	 * `silent` skips the loading flag (used by revision polling).
	 */
	async refresh(opts: { silent?: boolean } = {}): Promise<void> {
		const query = this.effectiveQuery;
		const token = ++this.#loadToken;
		const keep = Math.max(this.threads.length, PAGE_SIZE);
		if (!opts.silent) this.loading = true;
		try {
			const rows = await api.search(query, { limit: keep, offset: 0 });
			if (token !== this.#loadToken) return;
			this.threads = this.#respectPendingArchiveStates(rows);
			this.exhausted = rows.length < keep;
			this.error = null;
			this.#listFailedOffline = false;
			this.#loadedQuery = query;
			this.#fetchSnippets(rows);
		} catch (e) {
			if (token !== this.#loadToken) return;
			if (!opts.silent) {
				this.error = e instanceof ApiError ? e.detail : 'Failed to refresh';
				this.#listFailedOffline = e instanceof ApiError && e.connection !== null;
			}
		} finally {
			if (token === this.#loadToken && !opts.silent) this.loading = false;
		}
	}

	/**
	 * Optimistically set read state for rows already loaded in the list and
	 * immediately adjust the title/sidebar unread-thread counts. Because the API
	 * uses the same thread cardinality, one changed row is exactly one count.
	 * The returned snapshot supports an exact UI rollback on request failure.
	 */
	patchUnread(threadIds: string[], unread: boolean): UnreadPatch[] {
		return this.#setUnreadStates(new Map(threadIds.map((id) => [id, unread])));
	}

	beginUnreadMutation(): void {
		this.#pendingUnreadMutations += 1;
	}

	endUnreadMutation(): void {
		this.#pendingUnreadMutations = Math.max(0, this.#pendingUnreadMutations - 1);
		if (this.#pendingUnreadMutations === 0) void this.refreshUnreadCounts();
	}

	/** Restore the per-thread states returned by patchUnread. */
	restoreUnread(previous: UnreadPatch[]): void {
		this.#setUnreadStates(new Map(previous.map((p) => [p.thread, p.unread])));
	}

	#setUnreadStates(targets: Map<string, boolean>): UnreadPatch[] {
		const previous: UnreadPatch[] = [];
		let viewDelta = 0;
		let inboxDelta = 0;
		this.threads = this.threads.map((thread) => {
			const target = targets.get(thread.thread);
			if (target === undefined) return thread;
			const tags = thread.tags ?? [];
			const wasUnread = tags.includes('unread');
			if (wasUnread === target) return thread;
			previous.push({ thread: thread.thread, unread: wasUnread });
			const delta = target ? 1 : -1;
			viewDelta += delta;
			const inInbox = thread.in_inbox ?? tags.includes('inbox');
			if (inInbox) inboxDelta += delta;
			return {
				...thread,
				tags: target ? [...tags, 'unread'] : tags.filter((tag) => tag !== 'unread')
			};
		});
		this.#adjustUnreadCounts(viewDelta, inboxDelta);
		return previous;
	}

	#adjustUnreadCounts(viewDelta: number, inboxDelta: number): void {
		// Also invalidate requests when both deltas are zero: the underlying
		// operation may affect multiple unread messages represented by one row.
		this.#unreadMutationVersion += 1;
		if (this.viewUnreadCount !== null) {
			this.viewUnreadCount = Math.max(0, this.viewUnreadCount + viewDelta);
		}
		if (this.unreadCount !== null) {
			this.unreadCount = Math.max(0, this.unreadCount + inboxDelta);
		}
	}

	/** Optimistically drop threads from the list (archive, etc.). */
	removeThreads(threadIds: string[]): void {
		const drop = new Set(threadIds);
		this.threads = this.threads.filter((t) => !drop.has(t.thread));
	}

	/**
	 * Whether a row that has just been archived/un-archived should STAY in the
	 * current view. Derived from the active folder rather than a per-folder
	 * table:
	 *   - In All Mail every thread still matches `*`, so archiving/un-archiving
	 *     keeps the row (only its `inbox` tag / read state changes).
	 *   - In the Inbox the row is defined by `tag:inbox`, so archiving removes it
	 *     and un-archiving would add it (un-archive isn't offered from Inbox).
	 *   - In Unread the row is `tag:unread`; archiving also marks read (change 3),
	 *     so the row drops out for that reason.
	 *   - Flagged/Sent/Drafts don't gate on `inbox`, so an archive there keeps the
	 *     row (it still matches the preset).
	 * A search view (`q` active) is treated like All Mail — the row still matches
	 * the raw query, so keep it and just patch tags.
	 */
	archiveKeepsRow(archived: boolean): boolean {
		if (this.q.trim()) return true; // raw search: query is tag-agnostic
		switch (this.folder) {
			case 'inbox':
				return false; // defined by tag:inbox — archive drops it
			case 'unread':
				return !archived; // archive marks read → drops out of tag:unread
			default:
				return true; // all / flagged / sent / drafts still match
		}
	}

	/** Apply pending archive/spam intent to a server result before it reaches the UI. */
	#respectPendingArchiveStates(rows: ThreadSummary[]): ThreadSummary[] {
		return rows.flatMap((thread) => {
			if (this.#pendingSpamMoves.has(thread.thread)) return [];
			const pending = this.#pendingArchiveStates.get(thread.thread);
			if (pending === undefined) return [thread];
			const { archived, snoozedUntil } = pending;
			if (!this.archiveKeepsRow(archived)) return [];
			let tags = thread.tags ?? [];
			if (archived) {
				tags = tags.filter((tag) => tag !== 'inbox' && tag !== 'unread');
			} else if (!tags.includes('inbox')) {
				tags = [...tags, 'inbox'];
			}
			return [{ ...thread, tags, in_inbox: !archived, snoozed_until: snoozedUntil }];
		});
	}

	/**
	 * Release archive guards after the server write finishes. Bumping the load
	 * token also discards any search begun during the write with stale results.
	 */
	settleArchive(threadIds: string[]): void {
		for (const id of threadIds) this.#pendingArchiveStates.delete(id);
		this.#loadToken += 1;
		this.loading = false;
	}

	/**
	 * Apply an archive/un-archive to the local list optimistically, respecting
	 * the current view. When the row stays (All Mail, search, flagged…), its tags
	 * are patched in place — archive removes `inbox` (+`unread`, mirroring the
	 * server marking read), un-archive re-adds `inbox`. When the row leaves
	 * (Inbox, or Unread on archive) it is removed.
	 *
	 * A snooze is exactly an archive plus `snoozedUntil`, which surviving rows
	 * carry so they show their wake-up time. Any other archive move cancels a
	 * snooze server-side, so it clears that time.
	 *
	 * Returns the ORIGINAL thread objects (with their original indices) for every
	 * affected row, so a failed request can restore them verbatim via
	 * `revertArchive` regardless of whether they stayed or left.
	 */
	applyArchive(
		threadIds: string[],
		archived: boolean,
		snoozedUntil?: number
	): ArchivePatch[] {
		for (const id of threadIds) this.#pendingArchiveStates.set(id, { archived, snoozedUntil });
		// A search started before this click contains pre-mutation truth. Invalidate
		// it now; pendingArchiveStates handles searches that begin during the write.
		this.#loadToken += 1;
		this.loading = false;
		const ids = new Set(threadIds);
		const keep = this.archiveKeepsRow(archived);
		const affected: ArchivePatch[] = [];
		this.threads.forEach((t, index) => {
			if (!ids.has(t.thread)) return;
			const tags = t.tags ?? [];
			const wasUnread = tags.includes('unread');
			const wasInboxUnread = (t.in_inbox ?? tags.includes('inbox')) && wasUnread;
			const nowInboxUnread = !archived && wasUnread;
			affected.push({
				thread: t,
				index,
				viewUnreadDelta: archived && wasUnread ? -1 : 0,
				inboxUnreadDelta: Number(nowInboxUnread) - Number(wasInboxUnread)
			});
		});
		if (keep) {
			this.threads = this.threads.map((t) => {
				if (!ids.has(t.thread)) return t;
				let tags = t.tags ?? [];
				if (archived) {
					tags = tags.filter((x) => x !== 'inbox' && x !== 'unread');
				} else if (!tags.includes('inbox')) {
					tags = [...tags, 'inbox'];
				}
				// Patch the server-computed inboxness too, so the Archive vs
				// Move-to-Inbox label flips without a refetch — critical for
				// mbsync rows, whose inboxness is folder-based and never reflected
				// in `tags`.
				return { ...t, tags, in_inbox: !archived, snoozed_until: snoozedUntil };
			});
		} else {
			this.threads = this.threads.filter((t) => !ids.has(t.thread));
		}
		this.#adjustUnreadCounts(
			affected.reduce((sum, a) => sum + a.viewUnreadDelta, 0),
			affected.reduce((sum, a) => sum + a.inboxUnreadDelta, 0)
		);
		return affected;
	}

	/**
	 * Roll back an applyArchive: restore every affected row to its original object
	 * and position. Rows that only had tags patched (stayed in view) are replaced
	 * with the original; rows that were removed are re-inserted at their index.
	 */
	revertArchive(affected: ArchivePatch[]): void {
		this.settleArchive(affected.map((a) => a.thread.thread));
		const originals = new Map(affected.map((a) => [a.thread.thread, a.thread]));
		// Replace surviving rows with their originals (undo tag patches).
		this.threads = this.threads.map((t) => originals.get(t.thread) ?? t);
		// Re-insert any rows that were removed, at their original index (ascending).
		const present = new Set(this.threads.map((t) => t.thread));
		for (const a of [...affected].sort((x, y) => x.index - y.index)) {
			if (!present.has(a.thread.thread)) this.restoreThread(a.thread, a.index);
		}
		this.#adjustUnreadCounts(
			-affected.reduce((sum, a) => sum + a.viewUnreadDelta, 0),
			-affected.reduce((sum, a) => sum + a.inboxUnreadDelta, 0)
		);
		void this.refreshUnreadCounts();
	}

	/**
	 * Undo a snooze locally: each affected row (the originals applyArchive
	 * returned) comes back to where it was, in the inbox with no wake-up time.
	 * The snooze marked them read and un-archiving leaves read state alone, so
	 * they return read — which is also why they don't go back into Unread.
	 * Guarded like an un-archive until settleArchive.
	 */
	restoreUnsnoozed(affected: ArchivePatch[]): void {
		for (const a of affected) this.#pendingArchiveStates.set(a.thread.thread, { archived: false });
		this.#loadToken += 1;
		this.loading = false;
		const insert = !!this.q.trim() || this.folder !== 'unread';
		for (const a of [...affected].sort((x, y) => x.index - y.index)) {
			const tags = (a.thread.tags ?? []).filter((t) => t !== 'unread');
			const row: ThreadSummary = {
				...a.thread,
				tags: tags.includes('inbox') ? tags : [...tags, 'inbox'],
				in_inbox: true,
				snoozed_until: undefined
			};
			if (this.threads.some((t) => t.thread === row.thread)) {
				this.threads = this.threads.map((t) => (t.thread === row.thread ? row : t));
			} else if (insert) {
				this.restoreThread(row, a.index);
			}
		}
	}

	/** Whether the list is the Spam folder (spam actions invert to "Not spam"). */
	get inSpamView(): boolean {
		return !this.q.trim() && this.folder === 'spam';
	}

	/**
	 * Optimistically move threads into Spam (`spam = true`) or out of it back to
	 * the Inbox (`spam = false`). Either way the row leaves the current view, the
	 * same transaction shape as applyArchive: a pending guard stops stale server
	 * results resurrecting it, unread counters move now, and the returned
	 * originals let revertSpam restore rows verbatim on failure.
	 */
	applySpam(threadIds: string[], spam: boolean): ArchivePatch[] {
		for (const id of threadIds) this.#pendingSpamMoves.add(id);
		this.#loadToken += 1;
		this.loading = false;
		const ids = new Set(threadIds);
		const affected: ArchivePatch[] = [];
		this.threads.forEach((t, index) => {
			if (!ids.has(t.thread)) return;
			const tags = t.tags ?? [];
			const wasUnread = tags.includes('unread');
			const wasInboxUnread = (t.in_inbox ?? tags.includes('inbox')) && wasUnread;
			affected.push({
				thread: t,
				index,
				viewUnreadDelta: wasUnread ? -1 : 0,
				// Spam drops it from the Inbox; Not spam lands it there (read state kept).
				inboxUnreadDelta: spam ? -Number(wasInboxUnread) : Number(wasUnread && !wasInboxUnread)
			});
		});
		this.threads = this.threads.filter((t) => !ids.has(t.thread));
		this.#adjustUnreadCounts(
			affected.reduce((sum, a) => sum + a.viewUnreadDelta, 0),
			affected.reduce((sum, a) => sum + a.inboxUnreadDelta, 0)
		);
		return affected;
	}

	/** Release spam-move guards after the server write finishes. */
	settleSpam(threadIds: string[]): void {
		for (const id of threadIds) this.#pendingSpamMoves.delete(id);
		this.#loadToken += 1;
		this.loading = false;
	}

	/** Roll back an applySpam: re-insert rows at their original positions. */
	revertSpam(affected: ArchivePatch[]): void {
		this.settleSpam(affected.map((a) => a.thread.thread));
		for (const a of [...affected].sort((x, y) => x.index - y.index)) {
			this.restoreThread(a.thread, a.index);
		}
		this.#adjustUnreadCounts(
			-affected.reduce((sum, a) => sum + a.viewUnreadDelta, 0),
			-affected.reduce((sum, a) => sum + a.inboxUnreadDelta, 0)
		);
		void this.refreshUnreadCounts();
	}

	/** Re-insert a thread that was optimistically removed (rollback). */
	restoreThread(thread: ThreadSummary, index: number): void {
		if (this.threads.some((t) => t.thread === thread.thread)) return;
		const i = Math.max(0, Math.min(index, this.threads.length));
		this.threads = [...this.threads.slice(0, i), thread, ...this.threads.slice(i)];
	}

	/**
	 * Fire-and-forget: fetch snippets for the given rows that don't already have
	 * one cached (keyed by thread + newest timestamp). Batched at 100 per call
	 * to match the server cap. Never throws — snippets are best-effort.
	 */
	#fetchSnippets(rows: ThreadSummary[]): void {
		const pending = rows.filter((r) => {
			if (this.#snippetCache.has(r.thread, r.timestamp)) return false;
			this.#snippetCache.markInFlight(r.thread, r.timestamp);
			return true;
		});
		if (pending.length === 0) return;
		const epoch = this.#sessionEpoch;
		for (let i = 0; i < pending.length; i += 100) {
			const batch = pending.slice(i, i + 100);
			void api
				.snippets(batch.map((r) => ({ thread: r.thread, timestamp: r.timestamp })))
				.then((map) => {
					if (epoch !== this.#sessionEpoch) return;
					this.snippets = this.#snippetCache.putMany(map);
				})
				.catch(() => {
					if (epoch !== this.#sessionEpoch) return;
					// Best-effort; allow a later retry by forgetting these keys.
					for (const r of batch) this.#snippetCache.unmark(r.thread, r.timestamp);
				});
		}
	}

	// ---- health & presets ----

	loadPresets(): Promise<void> {
		if (this.presets) return Promise.resolve();
		if (this.#presetsLoad) return this.#presetsLoad;
		this.#presetsLoad = (async () => {
			try {
				this.presets = await api.queries();
				this.#presetsVersion++;
			} catch {
				// Permit fallback views after startup, then retry on the health cadence.
			}
		})().finally(() => { this.#presetsLoad = null; });
		return this.#presetsLoad;
	}

	/**
	 * Reconcile unread-thread counts for the browser title and sidebar.
	 *
	 * Authoritative refreshes are paused while an optimistic read/archive write
	 * is pending. The server necessarily still reports the pre-write count while
	 * that request waits behind mail-sync; accepting it would make the badge jump
	 * backwards until the mutation eventually completes. Rows already had this
	 * transaction guard via #pendingArchiveStates; counts must share it.
	 */
	refreshUnreadCounts(): Promise<void> {
		if (
			!this.ready ||
			this.#pendingUnreadMutations > 0 ||
			this.#pendingArchiveStates.size > 0 ||
			this.#pendingSpamMoves.size > 0
		) {
			return Promise.resolve();
		}
		const query = this.effectiveQuery;
		const inbox = this.inboxQuery;
		const version = this.#unreadMutationVersion;
		const presetsVersion = this.#presetsVersion;
		const key = `${version}\n${presetsVersion}\n${query}\n${inbox}`;
		if (this.#unreadRefresh?.key === key) return this.#unreadRefresh.promise;

		const request = (async () => {
			try {
				const viewRequest = api.threadCount(`(${query}) and tag:unread`);
				const [viewCount, inboxCount] = await Promise.all([
					viewRequest,
					query === inbox ? viewRequest : api.threadCount(`(${inbox}) and tag:unread`)
				]);
				if (
					query !== this.effectiveQuery ||
					inbox !== this.inboxQuery ||
					version !== this.#unreadMutationVersion ||
					presetsVersion !== this.#presetsVersion ||
					this.#pendingUnreadMutations > 0 ||
					this.#pendingArchiveStates.size > 0 ||
					this.#pendingSpamMoves.size > 0
				) return;
				this.viewUnreadCount = viewCount;
				this.unreadCount = inboxCount;
			} catch {
				// Leave the optimistic/last-known values on transient failures.
			}
		})();
		let tracked: Promise<void>;
		tracked = request.finally(() => {
			if (this.#unreadRefresh?.promise === tracked) this.#unreadRefresh = null;
		});
		this.#unreadRefresh = { key, promise: tracked };
		return tracked;
	}

	/**
	 * Refresh the total saved-drafts count (drives the Drafts nav entry).
	 *
	 * Deliberately does NOT fall back to FALLBACK_PRESETS: the fallback drafts
	 * query is the bare `tag:draft`, which matches any maildir file carrying the
	 * `D` flag anywhere in the tree (e.g. an old client's draft sitting in
	 * Trash). Counting that produced a phantom `Drafts (1)` badge whose folder
	 * view — using the real, account-scoped preset — was empty. Until the real
	 * presets land the count stays null and the nav entry stays hidden.
	 */
	async #refreshDraftsCount(): Promise<void> {
		const drafts = this.presets?.unified.drafts;
		if (!drafts) return;
		const version = this.#presetsVersion;
		try {
			const n = await api.threadCount(drafts);
			// Drop a response computed against a superseded preset set.
			if (version !== this.#presetsVersion) return;
			this.draftsCount = n;
		} catch {
			// Leave the last-known value on transient failures.
		}
	}

	async #pollHealth(refreshCounts = true, fromTimer = false): Promise<void> {
		if (refreshCounts && !this.ready) return;
		if (!accounts.loaded) void accounts.load();
		// A failed startup load leaves presets null (every view then falls back to
		// approximate queries); retry on the health cadence until they land.
		if (refreshCounts && !this.presets) await this.loadPresets();
		let revisionChanged = false;
		try {
			const h = await api.health();
			this.health = h;
			const nextRev = h.db?.revision ?? null;
			if (this.#lastRevision === null) {
				this.#lastRevision = nextRev;
			} else if (nextRev !== null && nextRev !== this.#lastRevision) {
				revisionChanged = true;
				this.#lastRevision = nextRev;
			}
			// Back after an outage: a list that failed to load gets another go.
			if (this.#listFailedOffline && this.ready && !this.loading) {
				this.#listFailedOffline = false;
				void this.refresh();
			}
		} catch {
			// Leave last-known health; SyncStatus shows staleness.
		}
		this.#scheduleConnectionRetry();
		// When SSE is connected and the DB revision has not changed since the last
		// event, skip redundant /api/count calls on the periodic health timer.
		const skipIdleCounts =
			fromTimer && this.#eventsConnected && !revisionChanged && this.unreadCount !== null;
		if (refreshCounts && this.ready && !skipIdleCounts) {
			void this.refreshUnreadCounts();
			void this.#refreshDraftsCount();
		}
	}

	async #pollRevision(): Promise<void> {
		// One check at a time: the sync watch polls faster than a slow link answers.
		if (!this.ready || this.#revisionInFlight) return;
		this.#revisionInFlight = true;
		try {
			const rev = await api.revision();
			await this.#applyRevision(rev.revision);
		} catch {
			// transient; try again next tick
		} finally {
			this.#revisionInFlight = false;
		}
	}

	async #applyRevision(revision: number): Promise<void> {
		if (this.#lastRevision !== null && revision !== this.#lastRevision) {
			this.#lastRevision = revision;
			await this.refresh({ silent: true });
			await this.#pollHealth();
		} else {
			this.#lastRevision = revision;
		}
	}

	// ---- lifecycle (layout calls) ----

	start(): void {
		if (!this.#bootstrap) {
			this.loading = true;
			this.#bootstrap = Promise.all([accounts.load(), this.loadPresets()]).then(() => {
				this.ready = true;
				void this.#refreshDraftsCount();
			});
		}
		void accounts.loadSettings();
		// Health can load alongside metadata, but URL sync owns the initial unread
		// counts. A late health response must not launch a second initial batch.
		void this.#pollHealth(false);
		// Poll only while the page is visible: a background tab makes no requests,
		// and catches up as soon as it is shown again.
		if (typeof document !== 'undefined' && !this.#onVisibility) {
			this.#onVisibility = () => {
				if (document.hidden) {
					this.#stopTimers();
				} else {
					void this.#pollRevision();
					void this.#pollHealth();
					this.#startTimers();
				}
			};
			document.addEventListener('visibilitychange', this.#onVisibility);
		}
		if (typeof document === 'undefined' || !document.hidden) this.#startTimers();
	}

	stop(): void {
		this.#stopTimers();
		if (this.#onVisibility) {
			document.removeEventListener('visibilitychange', this.#onVisibility);
			this.#onVisibility = null;
		}
	}

	/** Stop polling/SSE and clear all server-specific state (server switch / sign-out). */
	reset(): void {
		this.stop();
		this.#sessionEpoch += 1;
		this.#loadToken += 1;
		this.#bootstrap = null;
		this.#presetsLoad = null;
		this.#loadedQuery = null;
		this.#lastRevision = null;
		this.#listFailedOffline = false;
		this.#unreadRefresh = null;
		this.#pendingArchiveStates.clear();
		this.#pendingSpamMoves.clear();
		this.#pendingUnreadMutations = 0;
		this.threads = [];
		this.loading = false;
		this.error = null;
		this.exhausted = false;
		this.snippets = this.#snippetCache.clear();
		this.health = null;
		this.presets = null;
		this.ready = false;
		this.unreadCount = null;
		this.viewUnreadCount = null;
		this.draftsCount = null;
	}

	#startTimers(): void {
		this.#openEvents();
		if (!this.#revisionTimer && !this.#eventsConnected) {
			this.#revisionTimer = setInterval(() => void this.#pollRevision(), REVISION_POLL_MS);
		}
		if (!this.#healthTimer) {
			this.#healthTimer = setInterval(() => void this.#pollHealth(true, true), HEALTH_POLL_MS);
		}
	}

	/**
	 * Listen for revision changes instead of polling for them. A dropped stream
	 * reconnects by itself; until it does, polling covers.
	 */
	#openEvents(): void {
		if (this.#closeEvents) return;
		this.#closeEvents = openRevisionStream({
			onOpen: () => {
				this.#eventsConnected = true;
				if (this.#revisionTimer) {
					clearInterval(this.#revisionTimer);
					this.#revisionTimer = null;
				}
			},
			onError: () => {
				this.#eventsConnected = false;
				if (!this.#revisionTimer) {
					this.#revisionTimer = setInterval(() => void this.#pollRevision(), REVISION_POLL_MS);
				}
			},
			onRevision: (revision) => {
				if (this.ready) void this.#applyRevision(revision);
			}
		});
	}

	/** Re-check the server now (the sync-status "Try again" button). */
	checkConnection(): Promise<void> {
		return this.#pollHealth();
	}

	/** While the server is unreachable, check back sooner than the health cadence. */
	#scheduleConnectionRetry(): void {
		if (!connection.problem || this.#connectionRetryTimer) return;
		if (typeof document !== 'undefined' && document.hidden) return;
		this.#connectionRetryTimer = setTimeout(() => {
			this.#connectionRetryTimer = null;
			void this.#pollHealth();
		}, CONNECTION_RETRY_MS);
	}

	#stopTimers(): void {
		if (this.#connectionRetryTimer) {
			clearTimeout(this.#connectionRetryTimer);
			this.#connectionRetryTimer = null;
		}
		if (this.#closeEvents) {
			this.#closeEvents();
			this.#closeEvents = null;
			this.#eventsConnected = false;
		}
		if (this.#revisionTimer) {
			clearInterval(this.#revisionTimer);
			this.#revisionTimer = null;
		}
		if (this.#healthTimer) {
			clearInterval(this.#healthTimer);
			this.#healthTimer = null;
		}
	}
}

export const mail = new MailStore();
