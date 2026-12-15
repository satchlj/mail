<script lang="ts">
	import { mail } from '#lib/stores/mail.svelte.ts';
	import { ui } from '#lib/stores/ui.svelte.ts';
	import type { ThreadSummary } from '#lib/types.ts';
	import { Button } from '#lib/components/ui/button/index.ts';
	import { Skeleton } from '#lib/components/ui/skeleton/index.ts';
	import * as ContextMenu from '#lib/components/ui/context-menu/index.ts';
	import { isStackedLayout } from '#lib/layout.ts';
	import Archive from '@lucide/svelte/icons/archive';
	import ArchiveRestore from '@lucide/svelte/icons/archive-restore';
	import Trash2 from '@lucide/svelte/icons/trash-2';
	import Mail from '@lucide/svelte/icons/mail';
	import MailOpen from '@lucide/svelte/icons/mail-open';
	import Star from '@lucide/svelte/icons/star';
	import StarOff from '@lucide/svelte/icons/star-off';
	import SquareCheck from '@lucide/svelte/icons/square-check';
	import OctagonAlert from '@lucide/svelte/icons/octagon-alert';
	import MailCheck from '@lucide/svelte/icons/mail-check';
	import Ban from '@lucide/svelte/icons/ban';
	import Inbox from '@lucide/svelte/icons/inbox';
	import CircleAlert from '@lucide/svelte/icons/circle-alert';
	import Loader2 from '@lucide/svelte/icons/loader-2';
	import Clock from '@lucide/svelte/icons/clock';
	import ThreadRow from './ThreadRow.svelte';
	import ThreadActionSheet, { type RowAction } from './ThreadActionSheet.svelte';

	let {
		onArchive,
		onSnooze,
		onDelete,
		onToggleRead,
		onToggleFlag,
		onSpam,
		onBlock,
		isSpam
	}: {
		onArchive: (thread: ThreadSummary) => void;
		/** Open the snooze picker for this thread. */
		onSnooze: (thread: ThreadSummary) => void;
		onDelete: (thread: ThreadSummary) => void;
		onToggleRead: (thread: ThreadSummary) => void;
		onToggleFlag: (thread: ThreadSummary) => void;
		/** Report spam, or Not spam for a thread that already is spam. */
		onSpam: (thread: ThreadSummary) => void;
		/** Open the block-sender dialog for this thread's sender. */
		onBlock: (thread: ThreadSummary) => void;
		/** Whether a row is already spam (its spam action reads "Not spam"). */
		isSpam: (thread: ThreadSummary) => boolean;
	} = $props();

	// First-load skeleton: loading with nothing yet on screen.
	const initialLoading = $derived(mail.loading && mail.threads.length === 0);
	// Hard error with no rows to fall back to.
	const showError = $derived(!!mail.error && mail.threads.length === 0);
	const isEmpty = $derived(!mail.loading && !mail.error && mail.threads.length === 0);

	// Toggle a row's selection. Shift+click selects the inclusive range from the
	// last checkbox interaction; a plain click toggles just this row. The range
	// operation ADDS the whole span (matching Gmail), leaving prior selection.
	function toggleSelect(index: number, shiftKey: boolean) {
		const threads = mail.threads;
		if (shiftKey && ui.lastSelectedIndex !== null) {
			const lo = Math.min(ui.lastSelectedIndex, index);
			const hi = Math.max(ui.lastSelectedIndex, index);
			for (let i = lo; i <= hi; i++) {
				const t = threads[i];
				if (t) ui.selected.add(t.thread);
			}
		} else {
			const t = threads[index];
			if (t) ui.toggleSelected(t.thread);
		}
		ui.lastSelectedIndex = index;
	}

	// Infinite-scroll sentinel: observe it; when visible, ask for the next page.
	let sentinel = $state<HTMLDivElement | null>(null);
	$effect(() => {
		const el = sentinel;
		if (!el) return;
		const io = new IntersectionObserver(
			(entries) => {
				for (const entry of entries) {
					if (entry.isIntersecting) void mail.loadMore();
				}
			},
			{ rootMargin: '600px 0px' }
		);
		io.observe(el);
		return () => io.disconnect();
	});

	// ---- right-click row menu ----------------------------------------------
	// ONE context menu for the whole list (not one per row): the trigger wraps
	// the rows, and the row under the pointer is resolved when the menu opens.
	// Mouse only — touch/pen keep tap + swipe and get the same actions from a
	// press-and-hold sheet (below), so for them (and for right-clicks outside a
	// row) the trigger is disabled at event time; that also keeps bits-ui's own
	// touch long-press from opening this menu. bits-ui reads `disabled` after
	// our handlers run.
	let menuOpen = $state(false);
	let menuThread = $state<ThreadSummary | null>(null);
	let lastPointerType = $state('mouse');

	function onListPointerDown(e: PointerEvent) {
		lastPointerType = e.pointerType || 'mouse';
	}

	function onListContextMenu(e: MouseEvent) {
		// Chromium delivers contextmenu as a PointerEvent; fall back to the type of
		// the pointer that last went down (keyboard menu key → previous pointer).
		const type = (e as PointerEvent).pointerType || lastPointerType;
		lastPointerType = type;
		if (type !== 'mouse') {
			menuThread = null;
			return;
		}
		const row = (e.target as Element | null)?.closest<HTMLElement>('[data-row-index]');
		const index = row ? Number(row.dataset.rowIndex) : -1;
		menuThread = mail.threads[index] ?? null;
	}

	const menuDisabled = $derived(lastPointerType !== 'mouse' || !menuThread);

	// ---- press-and-hold sheet (touch / pen) ---------------------------------
	// The touch counterpart of the right-click menu: ThreadRow reports a long
	// press, and the same actions open in a bottom sheet.
	let sheetOpen = $state(false);
	let sheetThread = $state<ThreadSummary | null>(null);

	function onLongPress(index: number) {
		const t = mail.threads[index];
		if (!t) return;
		sheetThread = t;
		sheetOpen = true;
	}

	// ---- shared row actions --------------------------------------------------

	function selectRow(thread: ThreadSummary) {
		// Resolve the index now: the list may have changed while a menu was up.
		const index = mail.threads.findIndex((t) => t.thread === thread.thread);
		if (index === -1) return;
		// The stacked layout's only bulk UI is select mode (a layout question,
		// so it is decided by width).
		if (isStackedLayout()) ui.selectMode = true;
		toggleSelect(index, false);
	}

	/**
	 * Everything that can be done to one thread, in menu order and grouped by
	 * separators. ONE definition for both the right-click menu and the
	 * press-and-hold sheet, so the two can't drift apart. Archive and Snooze
	 * are hidden for spam (Not spam is the way out of there).
	 */
	function rowActions(thread: ThreadSummary): RowAction[][] {
		const tags = thread.tags ?? [];
		const unread = tags.includes('unread');
		const flagged = tags.includes('flagged');
		const inInbox = thread.in_inbox ?? tags.includes('inbox');
		const spam = isSpam(thread);
		const checked = ui.selected.has(thread.thread);
		const archive: RowAction[] = spam
			? []
			: [
					{
						id: 'archive',
						label: inInbox ? 'Archive' : 'Move to inbox',
						icon: inInbox ? Archive : ArchiveRestore,
						shortcut: 'e',
						run: () => onArchive(thread)
					},
					{ id: 'snooze', label: 'Snooze…', icon: Clock, shortcut: 'b', run: () => onSnooze(thread) }
				];
		return [
			[
				...archive,
				{
					id: 'read',
					label: unread ? 'Mark read' : 'Mark unread',
					icon: unread ? MailOpen : Mail,
					shortcut: 'm',
					run: () => onToggleRead(thread)
				},
				{
					id: 'flag',
					label: flagged ? 'Unflag' : 'Flag',
					icon: flagged ? StarOff : Star,
					shortcut: 's',
					run: () => onToggleFlag(thread)
				},
				{
					id: 'select',
					label: checked ? 'Deselect' : 'Select',
					icon: SquareCheck,
					shortcut: 'x',
					run: () => selectRow(thread)
				}
			],
			[
				{
					id: 'spam',
					label: spam ? 'Not spam' : 'Report spam',
					icon: spam ? MailCheck : OctagonAlert,
					shortcut: '!',
					run: () => onSpam(thread)
				},
				{ id: 'block', label: 'Block sender…', icon: Ban, run: () => onBlock(thread) }
			],
			[
				{
					id: 'delete',
					label: 'Delete',
					icon: Trash2,
					shortcut: '#',
					destructive: true,
					run: () => onDelete(thread)
				}
			]
		];
	}

	const menuActions = $derived(menuThread ? rowActions(menuThread) : []);
	const sheetActions = $derived(sheetThread ? rowActions(sheetThread) : []);

	// Keyboard cursor: scroll the selected row into view when the index moves.
	let listEl = $state<HTMLDivElement | null>(null);
	$effect(() => {
		const idx = ui.selectedIndex;
		if (idx < 0 || !listEl) return;
		const row = listEl.querySelector<HTMLElement>(`[data-row-index="${idx}"]`);
		row?.scrollIntoView({ block: 'nearest' });
	});
</script>

{#if initialLoading}
	<!-- Skeleton rows for the first load. Desktop: single-line 40px rows.
	     Mobile: the 3-line stacked block matching the real mobile ThreadRow
	     (sender + time / subject / snippet). -->
	<div class="flex flex-col divide-y">
		{#each Array(12) as _, i (i)}
			<!-- Desktop skeleton row -->
			<div class="hidden h-10 items-center gap-2.5 pr-3.5 pl-3 md:flex">
				<Skeleton class="size-[15px] shrink-0 rounded-[4px]" />
				<Skeleton class="size-[15px] shrink-0 rounded-[4px]" />
				<Skeleton class="h-3.5 w-[168px] shrink-0" />
				<Skeleton class="h-3.5 min-w-0 flex-1" />
				<Skeleton class="h-3 w-14 shrink-0" />
			</div>
			<!-- Mobile skeleton row -->
			<div class="flex flex-col gap-[7px] py-[13px] pr-4 pl-[14px] md:hidden">
				<div class="flex items-center gap-8">
					<Skeleton class="h-3.5 w-32" />
					<Skeleton class="ml-auto h-3 w-12" />
				</div>
				<Skeleton class="h-3.5 w-[75%]" />
				<Skeleton class="h-3 w-[90%]" />
			</div>
		{/each}
	</div>
{:else if showError}
	<div class="flex flex-col items-center justify-center gap-3 px-6 py-24 text-center">
		<CircleAlert class="size-8 text-destructive" />
		<div class="space-y-1">
			<p class="text-sm font-medium">Couldn't load mail</p>
			<p class="max-w-md text-xs text-muted-foreground">{mail.error}</p>
		</div>
		<Button variant="outline" size="sm" onclick={() => mail.refresh()}>Retry</Button>
	</div>
{:else if isEmpty}
	<div class="flex flex-col items-center justify-center gap-3 px-6 py-24 text-center">
		<Inbox class="size-8 text-muted-foreground" />
		<p class="text-sm font-medium">No mail — you're clear</p>
	</div>
{:else}
	<ContextMenu.Root bind:open={menuOpen}>
		<ContextMenu.Trigger
			disabled={menuDisabled}
			onpointerdown={onListPointerDown}
			oncontextmenu={onListContextMenu}
		>
			{#snippet child({ props })}
				<div
					{...props}
					bind:this={listEl}
					class="flex flex-col divide-y outline-none {ui.selectMode ? 'pb-40 md:pb-0' : ''}"
				>
					{#each mail.threads as thread, i (thread.thread)}
						<ThreadRow
							{thread}
							index={i}
							cursor={ui.selectedIndex === i}
							checked={ui.selected.has(thread.thread)}
							menuOpen={(menuOpen && menuThread?.thread === thread.thread) ||
								(sheetOpen && sheetThread?.thread === thread.thread)}
							onToggleSelect={toggleSelect}
							{onLongPress}
							{onArchive}
							{onDelete}
							{onToggleRead}
							{onToggleFlag}
						/>
					{/each}
				</div>
			{/snippet}
		</ContextMenu.Trigger>
		<ContextMenu.Content class="w-52" aria-label="Thread actions">
			{#each menuActions as group, gi (gi)}
				{#if gi > 0}
					<ContextMenu.Separator />
				{/if}
				{#each group as action (action.id)}
					<ContextMenu.Item
						variant={action.destructive ? 'destructive' : 'default'}
						onSelect={action.run}
					>
						<action.icon />
						{action.label}
						{#if action.shortcut}
							<ContextMenu.Shortcut>{action.shortcut}</ContextMenu.Shortcut>
						{/if}
					</ContextMenu.Item>
				{/each}
			{/each}
		</ContextMenu.Content>
	</ContextMenu.Root>

	<ThreadActionSheet bind:open={sheetOpen} thread={sheetThread} groups={sheetActions} />

	<!-- Loading-more indicator + sentinel. -->
	{#if !mail.exhausted}
		<div bind:this={sentinel} class="flex items-center justify-center py-6">
			{#if mail.loading}
				<Loader2 class="size-4 animate-spin text-muted-foreground" />
			{/if}
		</div>
	{/if}
{/if}
