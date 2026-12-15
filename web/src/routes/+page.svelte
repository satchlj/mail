<script lang="ts">
	import { onMount } from 'svelte';
	import { goto } from '$app/navigation';
	import { page } from '$app/state';
	import { toast } from '#lib/toast.ts';
	import { api, ApiError } from '#lib/api.ts';
	import { mail } from '#lib/stores/mail.svelte.ts';
	import { ui } from '#lib/stores/ui.svelte.ts';
	import { onListAction, type ListAction } from '#lib/keyboard.ts';
	import { accounts } from '#lib/stores/accounts.svelte.ts';
	import type { ThreadSummary } from '#lib/types.ts';
	import { Button } from '#lib/components/ui/button/index.ts';
	import { Checkbox } from '#lib/components/ui/checkbox/index.ts';
	import RefreshCw from '@lucide/svelte/icons/refresh-cw';
	import SquarePen from '@lucide/svelte/icons/square-pen';
	import Archive from '@lucide/svelte/icons/archive';
	import ArchiveRestore from '@lucide/svelte/icons/archive-restore';
	import Trash2 from '@lucide/svelte/icons/trash-2';
	import MailOpen from '@lucide/svelte/icons/mail-open';
	import Mail from '@lucide/svelte/icons/mail';
	import Star from '@lucide/svelte/icons/star';
	import StarOff from '@lucide/svelte/icons/star-off';
	import X from '@lucide/svelte/icons/x';
	import OctagonAlert from '@lucide/svelte/icons/octagon-alert';
	import MailCheck from '@lucide/svelte/icons/mail-check';
	import Clock from '@lucide/svelte/icons/clock';
	import ThreadList from '#lib/components/app/ThreadList.svelte';
	import BlockSenderDialog from '#lib/components/app/BlockSenderDialog.svelte';
	import SnoozePicker from '#lib/components/app/SnoozePicker.svelte';
	import { isStackedLayout } from '#lib/layout.ts';
	import { snoozedToast } from '#lib/snooze.ts';

	// ---- view header: title + total count (debounced) + refresh ----
	// The count is only shown on SEARCH views (folder views are title-only).

	let countValue = $state<number | null>(null);
	let countLoading = $state(false);

	// Search view = a user query is active. Folder views get no number.
	const isSearch = $derived(!!mail.q.trim());
	// Header title: folder name for folder views, plain "Search" for search views
	// (DESIGN2 list-header rule). Computed locally so the shared mail store's
	// viewTitle — used elsewhere, e.g. the tab title — stays untouched.
	const headerTitle = $derived(isSearch ? 'Search' : mail.viewTitle);

	// Debounced count of the current effective query. Re-runs whenever the query
	// changes; a trailing timer avoids hammering /api/count during rapid nav.
	$effect(() => {
		if (!mail.ready || !isSearch) {
			countValue = null;
			countLoading = false;
			return;
		}
		const query = mail.effectiveQuery;
		countLoading = true;
		let cancelled = false;
		const timer = setTimeout(async () => {
			try {
				const n = await api.threadCount(query);
				if (!cancelled) countValue = n;
			} catch {
				if (!cancelled) countValue = null;
			} finally {
				if (!cancelled) countLoading = false;
			}
		}, 300);
		return () => {
			cancelled = true;
			clearTimeout(timer);
		};
	});

	// Range readout: "1–N" where N is the loaded thread count. Shown once rows
	// exist (both folder and search views).
	const rangeReadout = $derived(mail.threads.length > 0 ? `1–${mail.threads.length}` : '');

	// Folder views show "Name (unread)"; search views stay plain "Search".
	const tabTitle = $derived(
		isSearch
			? 'Search'
			: `${mail.viewTitle}${mail.viewUnreadCount ? ` (${mail.viewUnreadCount})` : ''}`
	);

	function refresh() {
		// "Refresh" means: force a real sync run (gmail + migadu), then refetch.
		void mail.forceSync();
	}

	// ---- keyboard cursor bookkeeping ----

	// Keep the cursor within bounds as the list grows/shrinks (archive, reload).
	$effect(() => {
		const n = mail.threads.length;
		if (ui.selectedIndex >= n) ui.selectedIndex = n - 1;
	});

	// Reset the cursor AND clear any bulk selection when the view (query) changes.
	let lastQuery = $state<string | null>(null);
	$effect(() => {
		const q = mail.effectiveQuery;
		if (q !== lastQuery) {
			lastQuery = q;
			ui.selectedIndex = -1;
			ui.exitSelectMode();
		}
	});

	// ---- bulk selection derived state ----

	const selectedCount = $derived(ui.selected.size);
	// The bulk bar shows when a selection exists OR mobile bulk-select mode is on
	// (so the mobile "Select" button reveals the bar even before a row is picked).
	const hasSelection = $derived(selectedCount > 0 || ui.selectMode);
	const total = $derived(mail.threads.length);
	// Select-all reflects the LOADED threads; indeterminate when partial.
	const allSelected = $derived(total > 0 && selectedCount >= total);
	const someSelected = $derived(selectedCount > 0 && selectedCount < total);

	/** The currently-selected threads, in list order (for optimistic rollback). */
	function selectedThreads(): { thread: ThreadSummary; index: number }[] {
		const out: { thread: ThreadSummary; index: number }[] = [];
		mail.threads.forEach((t, index) => {
			if (ui.selected.has(t.thread)) out.push({ thread: t, index });
		});
		return out;
	}

	function toggleSelectAll() {
		if (allSelected) {
			ui.clearSelected();
		} else {
			for (const t of mail.threads) ui.selected.add(t.thread);
			ui.lastSelectedIndex = null;
		}
	}

	// Mobile touch targets must not depend on the browser's compatibility click:
	// Android may delay it, omit it, or deliver it after reactive text/layout
	// changes. Commit a clean touch/pen tap on pointerup, then consume its
	// follow-up click. Mouse and keyboard clicks continue through onclick.
	const SELECT_ALL_TAP_SLOP = 12;
	let selectAllPointerId: number | null = null;
	let selectAllStartX = 0;
	let selectAllStartY = 0;
	let selectAllMoved = false;
	let ignoreNextSelectAllPointerClick = false;

	function onSelectAllPointerDown(e: PointerEvent) {
		if (e.pointerType === 'mouse') {
			ignoreNextSelectAllPointerClick = false;
			return;
		}
		selectAllPointerId = e.pointerId;
		selectAllStartX = e.clientX;
		selectAllStartY = e.clientY;
		selectAllMoved = false;
	}

	function onSelectAllPointerMove(e: PointerEvent) {
		if (selectAllPointerId === null || e.pointerId !== selectAllPointerId) return;
		if (
			Math.abs(e.clientX - selectAllStartX) > SELECT_ALL_TAP_SLOP ||
			Math.abs(e.clientY - selectAllStartY) > SELECT_ALL_TAP_SLOP
		) {
			selectAllMoved = true;
		}
	}

	function onSelectAllPointerUp(e: PointerEvent) {
		if (selectAllPointerId === null || e.pointerId !== selectAllPointerId) return;
		ignoreNextSelectAllPointerClick = true;
		if (!selectAllMoved) toggleSelectAll();
		selectAllPointerId = null;
		selectAllMoved = false;
	}

	function onSelectAllPointerCancel(e: PointerEvent) {
		if (selectAllPointerId !== null && e.pointerId === selectAllPointerId) {
			selectAllPointerId = null;
			selectAllMoved = false;
		}
	}

	function onSelectAllClick(e: MouseEvent) {
		if (ignoreNextSelectAllPointerClick && e.detail > 0) {
			ignoreNextSelectAllPointerClick = false;
			e.preventDefault();
			e.stopPropagation();
			return;
		}
		toggleSelectAll();
	}

	// ---- shared row/thread actions (used by hover buttons AND the keyboard bus) ----

	/**
	 * Whether a client-side undo is meaningful for this thread. lieer (Gmail-kind)
	 * archive/trash is a tag change the client can reverse (re-add `inbox`, drop
	 * `trash`); mbsync (Migadu-kind) physically moves the maildir file, so there
	 * is no client-side undo. A thread that carries ANY lieer account tag can be
	 * undone. (Before /api/config loads, no account tags match → no undo offered,
	 * which is the safe default.)
	 */
	function canUndoThread(thread: ThreadSummary): boolean {
		const tags = thread.tags ?? [];
		return accounts.list.some((a) => a.kind === 'lieer' && tags.includes(a.tag));
	}

	/** Resolve every message id in a thread (archive/tag need message ids). */
	async function threadMessageIds(threadId: string): Promise<string[]> {
		const t = await api.thread(threadId);
		return t.messages.map((m) => m.id);
	}

	/**
	 * Whether a thread currently sits in the inbox (drives Archive vs
	 * Move-to-Inbox). Uses the server-computed `in_inbox` — correct for BOTH
	 * account kinds (mbsync inboxness is folder-based, never tagged `inbox`).
	 * Falls back to the tags check only when the field is absent (old server).
	 */
	function threadInInbox(thread: ThreadSummary): boolean {
		return thread.in_inbox ?? (thread.tags ?? []).includes('inbox');
	}

	/**
	 * Context-aware single-row action: archive an inboxed thread, or move an
	 * already-archived thread back to the inbox. The optimistic list update is
	 * view-aware (mail.applyArchive keeps the row in All Mail / search, drops it
	 * from the Inbox), and archive also marks read server-side (change 3).
	 */
	async function archiveThread(thread: ThreadSummary) {
		const archived = threadInInbox(thread); // true → we're archiving
		const index = mail.threads.findIndex((t) => t.thread === thread.thread);
		const affected = mail.applyArchive([thread.thread], archived);
		ui.selected.delete(thread.thread);
		if (!mail.archiveKeepsRow(archived) && ui.selectedIndex > index && index !== -1) {
			ui.selectedIndex -= 1;
		}

		try {
			const ids = await threadMessageIds(thread.thread);
			await (archived ? api.archive(ids) : api.unarchive(ids));
			mail.settleArchive([thread.thread]);
			void mail.refreshUnreadCounts();
		} catch (e) {
			mail.revertArchive(affected);
			const detail = e instanceof ApiError ? e.detail : 'Action failed';
			toast.error(archived ? 'Failed to archive' : 'Failed to move to inbox', {
				description: detail
			});
		}
	}

	/**
	 * Snooze one thread: archive's exact transaction (view-aware optimistic
	 * update, cursor adjustment, rollback on failure) plus a wake-up time. The
	 * toast's Undo moves it straight back to the inbox.
	 */
	async function snoozeThread(thread: ThreadSummary, until: number) {
		const index = mail.threads.findIndex((t) => t.thread === thread.thread);
		const affected = mail.applyArchive([thread.thread], true, until);
		ui.selected.delete(thread.thread);
		if (!mail.archiveKeepsRow(true) && ui.selectedIndex > index && index !== -1) {
			ui.selectedIndex -= 1;
		}

		const target = { threads: [thread.thread] };
		try {
			await api.snooze(target, until);
			mail.settleArchive([thread.thread]);
			void mail.refreshUnreadCounts();
			snoozedToast(affected, until, target);
		} catch (e) {
			mail.revertArchive(affected);
			const detail = e instanceof ApiError ? e.detail : 'Action failed';
			toast.error('Failed to snooze', { description: detail });
		}
	}

	// One picker for the whole list: a single row (row menu / sheet / `b` on the
	// cursor) or, with `null`, the current selection (bulk bar / `b`).
	let snoozeOpen = $state(false);
	let snoozeRow = $state<ThreadSummary | null>(null);
	let snoozeCount = $state(1);
	function openSnooze(thread: ThreadSummary | null) {
		snoozeRow = thread;
		snoozeCount = thread ? 1 : selectedCount;
		snoozeOpen = true;
	}
	function onSnoozePicked(until: number) {
		if (!snoozeRow) {
			void bulkSnooze(until);
			return;
		}
		// Act on the row as it is now (it may have refreshed while the picker was up).
		const id = snoozeRow.thread;
		const row = mail.threads.find((t) => t.thread === id);
		if (row) void snoozeThread(row, until);
	}

	async function deleteThread(thread: ThreadSummary) {
		// Optimistic: remember position, slide the row out immediately.
		const index = mail.threads.findIndex((t) => t.thread === thread.thread);
		mail.removeThreads([thread.thread]);
		ui.selected.delete(thread.thread);
		if (ui.selectedIndex > index && index !== -1) ui.selectedIndex -= 1;

		// Undo is only meaningful for lieer accounts (reversing a tag change).
		// mbsync delete physically moves the file to Trash, so no undo there.
		const canUndo = canUndoThread(thread);

		let ids: string[];
		try {
			ids = await threadMessageIds(thread.thread);
			await api.trash(ids);
			// Deleting unread mail changes both unread counts; reconcile against
			// the server (removeThreads alone doesn't touch the counters).
			void mail.refreshUnreadCounts();
		} catch (e) {
			// Rollback: put the row back where it was and surface the error.
			mail.restoreThread(thread, index === -1 ? 0 : index);
			const detail = e instanceof ApiError ? e.detail : 'Delete failed';
			toast.error('Failed to delete', { description: detail });
			return;
		}

		if (canUndo) {
			toast.success('Deleted', {
				action: {
					label: 'Undo',
					onClick: () => void undoDelete(thread, index, ids)
				}
			});
		}
	}

	async function undoDelete(thread: ThreadSummary, index: number, ids: string[]) {
		// Optimistically restore the row, then reverse the trash tag server-side
		// (drop `trash`, re-add `inbox`) so lieer moves it back on the next push.
		mail.restoreThread(thread, index === -1 ? 0 : index);
		try {
			await api.tag(ids, { add: ['inbox'], remove: ['trash'] });
		} catch (e) {
			mail.removeThreads([thread.thread]);
			const detail = e instanceof ApiError ? e.detail : 'Undo failed';
			toast.error('Failed to undo', { description: detail });
		}
	}

	async function toggleRead(thread: ThreadSummary) {
		const wasUnread = (thread.tags ?? []).includes('unread');
		// Optimistic row + title/sidebar counts update together.
		mail.beginUnreadMutation();
		const previous = mail.patchUnread([thread.thread], !wasUnread);
		try {
			const ids = await threadMessageIds(thread.thread);
			await api.tag(ids, wasUnread ? { remove: ['unread'] } : { add: ['unread'] });
		} catch (e) {
			mail.restoreUnread(previous);
			const detail = e instanceof ApiError ? e.detail : 'Update failed';
			toast.error(wasUnread ? 'Failed to mark read' : 'Failed to mark unread', {
				description: detail
			});
		} finally {
			mail.endUnreadMutation();
		}
	}

	async function toggleFlag(thread: ThreadSummary) {
		const wasFlagged = (thread.tags ?? []).includes('flagged');
		patchTags(thread.thread, (tags) =>
			wasFlagged ? tags.filter((t) => t !== 'flagged') : [...tags, 'flagged']
		);
		try {
			const ids = await threadMessageIds(thread.thread);
			await api.tag(ids, wasFlagged ? { remove: ['flagged'] } : { add: ['flagged'] });
		} catch (e) {
			patchTags(thread.thread, (tags) =>
				wasFlagged ? [...tags, 'flagged'] : tags.filter((t) => t !== 'flagged')
			);
			const detail = e instanceof ApiError ? e.detail : 'Update failed';
			toast.error(wasFlagged ? 'Failed to unflag' : 'Failed to flag', { description: detail });
		}
	}

	// ---- spam / block ----

	/**
	 * Whether a row is already spam: everything in the Spam folder, plus lieer
	 * rows carrying the `spam` tag in other views (search). mbsync Junk is
	 * folder-based, so outside the Spam folder only the view can tell.
	 */
	function rowIsSpam(thread: ThreadSummary): boolean {
		return mail.inSpamView || (thread.tags ?? []).includes('spam');
	}

	/**
	 * Report threads as spam (or, when every one already is spam, move them back
	 * out with Not spam). Optimistic like archive: rows leave the view now, a
	 * failure restores them. Success offers Undo, which sends the opposite move.
	 */
	async function moveSpam(picked: ThreadSummary[], afterSuccess?: () => void) {
		if (picked.length === 0) return;
		const ids = picked.map((t) => t.thread);
		const toSpam = !picked.every(rowIsSpam);
		const firstIndex = mail.threads.findIndex((t) => t.thread === ids[0]);
		const affected = mail.applySpam(ids, toSpam);
		for (const id of ids) ui.selected.delete(id);
		if (picked.length === 1 && ui.selectedIndex > firstIndex && firstIndex !== -1) {
			ui.selectedIndex -= 1;
		}
		try {
			await (toSpam ? api.spam({ threads: ids }) : api.notspam({ threads: ids }));
			mail.settleSpam(ids);
			void mail.refreshUnreadCounts();
			afterSuccess?.();
			toast.success(
				toSpam
					? picked.length === 1 ? 'Reported as spam' : `${picked.length} reported as spam`
					: picked.length === 1 ? 'Moved to Inbox' : `${picked.length} moved to Inbox`,
				{ action: { label: 'Undo', onClick: () => void undoSpam(affected, toSpam) } }
			);
		} catch (e) {
			mail.revertSpam(affected);
			const detail = e instanceof ApiError ? e.detail : 'Action failed';
			toast.error(toSpam ? 'Failed to report spam' : 'Failed to move to Inbox', {
				description: detail
			});
		}
	}

	async function undoSpam(affected: { thread: ThreadSummary; index: number }[], wasToSpam: boolean) {
		const ids = affected.map((a) => a.thread.thread);
		for (const a of [...affected].sort((x, y) => x.index - y.index)) {
			mail.restoreThread(a.thread, a.index);
		}
		try {
			await (wasToSpam ? api.notspam({ threads: ids }) : api.spam({ threads: ids }));
		} catch (e) {
			mail.removeThreads(ids);
			const detail = e instanceof ApiError ? e.detail : 'Undo failed';
			toast.error('Failed to undo', { description: detail });
		}
		void mail.refresh({ silent: true });
		void mail.refreshUnreadCounts();
	}

	const spamThread = (thread: ThreadSummary) => moveSpam([thread]);
	const bulkSpam = () =>
		moveSpam(
			selectedThreads().map((p) => p.thread),
			exitMobileSelectModeAfterBulkSuccess
		);
	const bulkAllSpam = $derived(
		selectedCount > 0 && selectedThreads().every((p) => rowIsSpam(p.thread))
	);

	// One dialog instance for the whole list; the row decides whose sender.
	let blockOpen = $state(false);
	let blockRow = $state<ThreadSummary | null>(null);
	function blockThread(thread: ThreadSummary) {
		blockRow = thread;
		blockOpen = true;
	}

	/** Replace a single thread's tags in the mail store (immutable update). */
	function patchTags(threadId: string, fn: (tags: string[]) => string[]) {
		mail.threads = mail.threads.map((t) =>
			t.thread === threadId ? { ...t, tags: fn(t.tags ?? []) } : t
		);
	}

	function openThread(thread: ThreadSummary) {
		goto(`/thread/${encodeURIComponent(thread.thread)}${page.url.search}`, {
			state: { threadMessageCount: thread.total ?? thread.matched ?? 1 }
		});
	}

	// ---- bulk actions (single round-trip via the `threads` server param) ----

	// The bulk primary action archives UNLESS every selected thread is already
	// archived (uniform, no inbox-tagged threads) — then it becomes Move to
	// Inbox for the whole selection. Mixed or any-inboxed → Archive-all.
	const bulkAllArchived = $derived(
		selectedCount > 0 && selectedThreads().every((p) => !threadInInbox(p.thread))
	);

	/**
	 * A successful bottom-bar action completes the mobile selection workflow.
	 * Desktop keeps its existing checkbox lifecycle; `selectMode` is mobile-only.
	 */
	function exitMobileSelectModeAfterBulkSuccess() {
		if (ui.selectMode) ui.exitSelectMode();
	}

	/**
	 * Bulk primary action.
	 *   - Any selected thread has `inbox` (mixed included): archive-semantics for
	 *     EVERY selected thread — outcome archived + read (the server strips
	 *     `unread` even for threads already out of the inbox). One api.archive.
	 *   - ALL selected threads are archived: move the whole selection back to the
	 *     inbox in one api.unarchive. Read state untouched (established
	 *     un-archive semantics).
	 * The optimistic update respects the current view via mail.applyArchive.
	 */
	async function bulkArchive() {
		const picked = selectedThreads();
		if (picked.length === 0) return;
		const ids = picked.map((p) => p.thread.thread);
		const archiving = !bulkAllArchived; // capture before clearing selection

		// Optimistic view-aware update; `affected` holds the ORIGINAL rows (with
		// pre-action tags + indices) for error rollback.
		const affected = mail.applyArchive(ids, archiving);
		ui.clearSelected();

		try {
			await (archiving ? api.archive({ threads: ids }) : api.unarchive({ threads: ids }));
			mail.settleArchive(ids);
			void mail.refreshUnreadCounts();
			exitMobileSelectModeAfterBulkSuccess();
		} catch (e) {
			mail.revertArchive(affected);
			const detail = e instanceof ApiError
				? e.detail
				: archiving ? 'Archive failed' : 'Move to inbox failed';
			toast.error(archiving ? 'Failed to archive' : 'Failed to move to inbox', {
				description: detail
			});
		}
	}

	/** Bulk snooze: bulkArchive's transaction, plus a wake-up time and an Undo. */
	async function bulkSnooze(until: number) {
		const picked = selectedThreads();
		if (picked.length === 0) return;
		const ids = picked.map((p) => p.thread.thread);
		const affected = mail.applyArchive(ids, true, until);
		ui.clearSelected();

		const target = { threads: ids };
		try {
			await api.snooze(target, until);
			mail.settleArchive(ids);
			void mail.refreshUnreadCounts();
			exitMobileSelectModeAfterBulkSuccess();
			snoozedToast(affected, until, target, ids.length);
		} catch (e) {
			mail.revertArchive(affected);
			const detail = e instanceof ApiError ? e.detail : 'Snooze failed';
			toast.error('Failed to snooze', { description: detail });
		}
	}

	/** Bulk delete (move to Trash) every selected thread; rollback all on failure. */
	async function bulkTrash() {
		const picked = selectedThreads();
		if (picked.length === 0) return;
		const ids = picked.map((p) => p.thread.thread);

		// Optimistic: drop all selected rows now.
		mail.removeThreads(ids);
		ui.clearSelected();

		try {
			await api.trash({ threads: ids });
			void mail.refreshUnreadCounts();
			exitMobileSelectModeAfterBulkSuccess();
		} catch (e) {
			// Rollback: re-insert each removed row at its original index (ascending
			// so earlier inserts don't shift later ones).
			for (const p of picked) mail.restoreThread(p.thread, p.index);
			const detail = e instanceof ApiError ? e.detail : 'Delete failed';
			toast.error('Failed to delete', { description: detail });
		}
	}

	/**
	 * Bulk tag patch (read/unread/flag/unflag) over the selection: one optimistic
	 * local patch across all rows + a single api.tag call, rolled back on error.
	 */
	async function bulkTag(
		opts: { add?: string; remove?: string },
		verb: string
	) {
		const ids = selectedThreads().map((p) => p.thread.thread);
		if (ids.length === 0) return;
		const idSet = new Set(ids);

		const add = opts.add;
		const remove = opts.remove;
		const apply = (tags: string[]): string[] => {
			let next = tags;
			if (add && !next.includes(add)) next = [...next, add];
			if (remove) next = next.filter((t) => t !== remove);
			return next;
		};
		const revert = (tags: string[]): string[] => {
			let next = tags;
			if (add) next = next.filter((t) => t !== add);
			if (remove && !next.includes(remove)) next = [...next, remove];
			return next;
		};

		// Unread changes also update title/sidebar counts immediately. Other tags
		// use the ordinary row-only patch.
		const unreadTarget = add === 'unread' ? true : remove === 'unread' ? false : null;
		if (unreadTarget !== null) mail.beginUnreadMutation();
		const unreadPrevious = unreadTarget === null ? [] : mail.patchUnread(ids, unreadTarget);
		if (unreadTarget === null) {
			mail.threads = mail.threads.map((t) =>
				idSet.has(t.thread) ? { ...t, tags: apply(t.tags ?? []) } : t
			);
		}

		try {
			await api.tag({
				threads: ids,
				add: add ? [add] : [],
				remove: remove ? [remove] : []
			});
			exitMobileSelectModeAfterBulkSuccess();
		} catch (e) {
			if (unreadTarget !== null) {
				mail.restoreUnread(unreadPrevious);
			} else {
				mail.threads = mail.threads.map((t) =>
					idSet.has(t.thread) ? { ...t, tags: revert(t.tags ?? []) } : t
				);
			}
			const detail = e instanceof ApiError ? e.detail : 'Update failed';
			toast.error('Failed to update', { description: detail });
		} finally {
			if (unreadTarget !== null) mail.endUnreadMutation();
		}
	}

	const bulkMarkRead = () => bulkTag({ remove: 'unread' }, 'marked read');
	const bulkMarkUnread = () => bulkTag({ add: 'unread' }, 'marked unread');
	const bulkFlag = () => bulkTag({ add: 'flagged' }, 'flagged');
	const bulkUnflag = () => bulkTag({ remove: 'flagged' }, 'unflagged');

	// ---- keyboard action bus (list scope) ----
	// The keys-pwa dispatcher moves ui.selectedIndex (j/k) and emits actions. When
	// a bulk selection is active, e/b/m/s act on the SELECTION; otherwise they act
	// on the cursor row. `x` toggles selection on the cursor row (with range anchor).
	onMount(() => {
		if (typeof onListAction !== 'function') return;
		let unsub: (() => void) | void;
		try {
			unsub = onListAction((action: ListAction) => {
				const idx = ui.selectedIndex;
				const thread = idx >= 0 ? mail.threads[idx] : undefined;

				// `x` is always about the cursor row (select/deselect it).
				if (action === 'toggleSelect') {
					if (!thread) return;
					// Selecting on the stacked layout enters select mode — that layout's
					// only bulk UI (the checkbox toolbar is md-only) — whatever the
					// input device. This is a LAYOUT decision, so it stays width-based;
					// interaction affordances (hover toolbar, swipe) key off the pointer.
					if (isStackedLayout()) ui.selectMode = true;
					ui.toggleSelected(thread.thread);
					ui.lastSelectedIndex = idx;
					return;
				}

				// With an active selection, e/b/#/m/s operate on the whole selection.
				if (hasSelection) {
					switch (action) {
						case 'archive':
							void bulkArchive();
							return;
						case 'snooze':
							// Like the bulk bar: no snoozing spam back into the inbox.
							if (selectedCount > 0 && !bulkAllSpam) openSnooze(null);
							return;
						case 'delete':
							void bulkTrash();
							return;
						case 'toggleRead':
							void bulkMarkRead();
							return;
						case 'toggleFlag':
							void bulkFlag();
							return;
						case 'spam':
							void bulkSpam();
							return;
						case 'open':
							// `open` still opens the cursor row even with a selection.
							break;
					}
				}

				if (!thread) return;
				switch (action) {
					case 'open':
						openThread(thread);
						break;
					case 'archive':
						void archiveThread(thread);
						break;
					case 'snooze':
						// Hidden for spam in the row menus; same here.
						if (!rowIsSpam(thread)) openSnooze(thread);
						break;
					case 'delete':
						void deleteThread(thread);
						break;
					case 'toggleRead':
						void toggleRead(thread);
						break;
					case 'toggleFlag':
						void toggleFlag(thread);
						break;
					case 'spam':
						void spamThread(thread);
						break;
				}
			});
		} catch {
			return;
		}
		return () => {
			if (typeof unsub === 'function') unsub();
		};
	});
</script>

<svelte:head>
	<title>{tabTitle}</title>
</svelte:head>

<div class="flex w-full flex-col">
	<!-- List toolbar (h-42). Morphs into a bulk-action bar while a selection is
	     active. Left: select-all checkbox + view title. Right: range readout +
	     refresh. This checkbox toolbar is desktop-only; mobile uses the floating
	     action pill and bottom selection dock below. -->
	<div
		class="sticky top-0 z-10 hidden h-[42px] items-center gap-2 border-b bg-background/80 px-3.5 backdrop-blur supports-[backdrop-filter]:bg-background/60 md:flex"
	>
		{#if hasSelection}
			<!-- Bulk bar: select-all · N selected · actions · clear. The select-all
			     checkbox aligns with the per-row checkbox column. -->
			<div class="flex items-center">
				<Checkbox
					checked={allSelected}
					indeterminate={someSelected}
					onCheckedChange={toggleSelectAll}
					aria-label={allSelected ? 'Deselect all' : 'Select all'}
					class="size-[15px]"
				/>
			</div>
			<span class="shrink-0 text-[13px] font-medium whitespace-nowrap tabular-nums md:text-sm"
				>{selectedCount} selected</span
			>
			<div class="mx-1 hidden h-5 w-px bg-border md:block" aria-hidden="true"></div>

			<!-- Bulk primary action: Archive whenever ANY selected thread is inboxed
			     (mixed selections archive everything — outcome archived + read);
			     flips to Move to Inbox only when EVERY selected thread is already
			     archived (un-archives the whole selection, read state untouched). -->
			<Button
				variant="ghost"
				size="sm"
				class="h-8 px-2 md:px-3"
				onclick={bulkArchive}
				title={bulkAllArchived ? 'Move to inbox' : 'Archive'}
			>
				{#if bulkAllArchived}
					<ArchiveRestore class="size-4" />
					<span class="hidden sm:inline">To inbox</span>
				{:else}
					<Archive class="size-4" />
					<span class="hidden sm:inline">Archive</span>
				{/if}
			</Button>
			{#if !bulkAllSpam}
				<Button
					variant="ghost"
					size="sm"
					class="h-8 px-2 md:px-3"
					onclick={() => openSnooze(null)}
					disabled={selectedCount === 0}
					title="Snooze"
				>
					<Clock class="size-4" />
					<span class="hidden sm:inline">Snooze</span>
				</Button>
			{/if}
			<Button variant="ghost" size="sm" class="h-8 px-2 md:px-3" onclick={bulkTrash}>
				<Trash2 class="size-4" />
				<span class="hidden sm:inline">Delete</span>
			</Button>
			<Button variant="ghost" size="sm" class="h-8 px-2 md:px-3" onclick={bulkMarkRead}>
				<MailOpen class="size-4" />
				<span class="hidden sm:inline">Mark read</span>
			</Button>
			<Button variant="ghost" size="sm" class="h-8 px-2 md:px-3" onclick={bulkMarkUnread}>
				<Mail class="size-4" />
				<span class="hidden sm:inline">Mark unread</span>
			</Button>
			<Button variant="ghost" size="sm" class="h-8 px-2 md:px-3" onclick={bulkFlag}>
				<Star class="size-4" />
				<span class="hidden sm:inline">Flag</span>
			</Button>
			<Button variant="ghost" size="sm" class="h-8 px-2 md:px-3" onclick={bulkUnflag}>
				<StarOff class="size-4" />
				<span class="hidden sm:inline">Unflag</span>
			</Button>
			<Button
				variant="ghost"
				size="sm"
				class="h-8 px-2 md:px-3"
				onclick={bulkSpam}
				title={bulkAllSpam ? 'Not spam' : 'Report spam'}
			>
				{#if bulkAllSpam}
					<MailCheck class="size-4" />
					<span class="hidden lg:inline">Not spam</span>
				{:else}
					<OctagonAlert class="size-4" />
					<span class="hidden lg:inline">Spam</span>
				{/if}
			</Button>

			<div class="flex-1"></div>
			<Button
				variant="ghost"
				size="sm"
				class="h-8 px-2 md:px-3"
				onclick={() => ui.exitSelectMode()}
				aria-label="Clear selection"
			>
				<X class="size-4" />
				<span class="hidden sm:inline">Clear</span>
			</Button>
		{:else}
			<!-- Select-all checkbox: desktop only (mobile enters bulk-select via the
			     square-check button on the right, per the Mobile v1 prototype). -->
			<div class="hidden items-center md:flex">
				<Checkbox
					checked={allSelected}
					indeterminate={someSelected}
					onCheckedChange={toggleSelectAll}
					disabled={total === 0}
					aria-label="Select all"
					class="size-[15px]"
				/>
			</div>
			<h2 class="text-[15px] font-semibold tracking-tight md:text-sm">{headerTitle}</h2>
			<div class="flex-1"></div>
			{#if isSearch && countValue !== null && !countLoading}
				<!-- api.count is a MESSAGE count — search views show "N messages". -->
				<span class="hidden text-xs tabular-nums text-muted-foreground md:inline">
					{countValue} messages
				</span>
			{/if}
			{#if rangeReadout}
				<span class="hidden text-xs tabular-nums text-muted-foreground md:inline"
					>{rangeReadout}</span
				>
			{/if}
			<!-- Refresh: desktop only. On mobile the merged top bar (Header) owns the
			     select + refresh affordances (change 4). -->
			<Button
				variant="ghost"
				size="icon-sm"
				class="hidden size-[30px] text-foreground md:inline-flex"
				aria-label="Sync now"
				disabled={mail.loading || mail.syncing}
				onclick={refresh}
			>
				<RefreshCw class={mail.loading || mail.syncing ? 'size-[15px] animate-spin' : 'size-[15px]'} />
			</Button>
		{/if}
	</div>

	<ThreadList
		onArchive={archiveThread}
		onSnooze={openSnooze}
		onDelete={deleteThread}
		onToggleRead={toggleRead}
		onToggleFlag={toggleFlag}
		onSpam={spamThread}
		onBlock={blockThread}
		isSpam={rowIsSpam}
	/>
</div>

<BlockSenderDialog
	bind:open={blockOpen}
	threadId={blockRow?.thread ?? null}
	alreadySpam={blockRow ? rowIsSpam(blockRow) : false}
	onReportSpam={() => {
		const row = blockRow && mail.threads.find((t) => t.thread === blockRow?.thread);
		if (row) void spamThread(row);
	}}
/>

<SnoozePicker bind:open={snoozeOpen} count={snoozeCount} onPick={onSnoozePicked} />

<!-- Mobile bulk actions: thumb-reachable, visually detached from the message
     list like the reference's bottom pill. Every existing selection action is
     retained as a 44px icon target. -->
{#if ui.selectMode && selectedCount > 0}
	<div
		class="fixed left-1/2 z-50 flex max-w-[calc(100vw-24px)] -translate-x-1/2 items-center gap-0.5 rounded-full border bg-background/95 p-1.5 shadow-xl backdrop-blur md:hidden"
		style="bottom: calc(4.5rem + env(safe-area-inset-bottom))"
		role="toolbar"
		aria-label="Selected message actions"
	>
		<Button
			variant="ghost"
			size="icon"
			class="size-11 rounded-full"
			onclick={bulkArchive}
			aria-label={bulkAllArchived ? 'Move selected to inbox' : 'Archive selected'}
			title={bulkAllArchived ? 'Move to inbox' : 'Archive'}
		>
			{#if bulkAllArchived}
				<ArchiveRestore class="size-5" />
			{:else}
				<Archive class="size-5" />
			{/if}
		</Button>
		{#if !bulkAllSpam}
			<Button
				variant="ghost"
				size="icon"
				class="size-11 rounded-full"
				onclick={() => openSnooze(null)}
				aria-label="Snooze selected"
				title="Snooze"
			>
				<Clock class="size-5" />
			</Button>
		{/if}
		<Button
			variant="ghost"
			size="icon"
			class="size-11 rounded-full"
			onclick={bulkTrash}
			aria-label="Delete selected"
			title="Delete"
		>
			<Trash2 class="size-5" />
		</Button>
		<Button
			variant="ghost"
			size="icon"
			class="size-11 rounded-full"
			onclick={bulkMarkRead}
			aria-label="Mark selected read"
			title="Mark read"
		>
			<MailOpen class="size-5" />
		</Button>
		<Button
			variant="ghost"
			size="icon"
			class="size-11 rounded-full"
			onclick={bulkMarkUnread}
			aria-label="Mark selected unread"
			title="Mark unread"
		>
			<Mail class="size-5" />
		</Button>
		<Button
			variant="ghost"
			size="icon"
			class="size-11 rounded-full"
			onclick={bulkFlag}
			aria-label="Flag selected"
			title="Flag"
		>
			<Star class="size-5" />
		</Button>
		<Button
			variant="ghost"
			size="icon"
			class="size-11 rounded-full"
			onclick={bulkUnflag}
			aria-label="Unflag selected"
			title="Unflag"
		>
			<StarOff class="size-5" />
		</Button>
	</div>
{/if}

<!-- Mobile selection controls: anchored below the action pill so the message
     list stays visually stable and both controls remain thumb-reachable. -->
{#if ui.selectMode}
	<div
		class="fixed inset-x-0 bottom-0 z-40 border-t bg-background/95 backdrop-blur md:hidden"
		style="padding-bottom: env(safe-area-inset-bottom)"
		role="toolbar"
		aria-label="Selection controls"
	>
		<div class="flex h-14 items-center gap-2 px-2.5">
			<Button
				variant="ghost"
				size="icon-sm"
				class="size-10 shrink-0"
				onclick={() => ui.exitSelectMode()}
				aria-label="Exit select mode"
				title="Exit select mode"
			>
				<X class="size-5" />
			</Button>
			<span class="min-w-0 flex-1 text-[15px] font-semibold tabular-nums">
				{selectedCount} selected
			</span>
			<Button
				variant="outline"
				size="sm"
				class="h-10 shrink-0 rounded-full px-3.5"
				onpointerdown={onSelectAllPointerDown}
				onpointermove={onSelectAllPointerMove}
				onpointerup={onSelectAllPointerUp}
				onpointercancel={onSelectAllPointerCancel}
				onclick={onSelectAllClick}
				disabled={total === 0}
				aria-label={allSelected ? 'Deselect all' : 'Select all'}
			>
				{allSelected ? 'Deselect all' : 'Select all'}
			</Button>
		</div>
	</div>
{/if}

<!-- Mobile Compose FAB (below md only; desktop uses the sidebar Compose button). -->
{#if !ui.selectMode}
	<Button
		onclick={() => goto('/compose')}
		aria-label="Compose"
		title="Compose"
		class="fixed right-[18px] z-40 size-14 rounded-[18px] shadow-lg md:hidden"
		style="bottom: calc(1.25rem + env(safe-area-inset-bottom))"
	>
		<SquarePen class="size-6" />
	</Button>
{/if}
