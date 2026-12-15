<script lang="ts">
	import { goto } from '$app/navigation';
	import { page } from '$app/state';
	import type { ThreadSummary } from '#lib/types.ts';
	import { mail } from '#lib/stores/mail.svelte.ts';
	import { ui } from '#lib/stores/ui.svelte.ts';
	import { cn } from '#lib/utils.ts';
	import { Button } from '#lib/components/ui/button/index.ts';
	import { Checkbox } from '#lib/components/ui/checkbox/index.ts';
	import Archive from '@lucide/svelte/icons/archive';
	import ArchiveRestore from '@lucide/svelte/icons/archive-restore';
	import Trash2 from '@lucide/svelte/icons/trash-2';
	import Mail from '@lucide/svelte/icons/mail';
	import MailOpen from '@lucide/svelte/icons/mail-open';
	import Star from '@lucide/svelte/icons/star';
	import Check from '@lucide/svelte/icons/check';
	import Clock from '@lucide/svelte/icons/clock';
	import { fullDate, listTime, wakeTime } from '#lib/format.ts';

	let {
		thread,
		index,
		cursor,
		checked,
		menuOpen = false,
		onToggleSelect,
		onLongPress,
		onArchive,
		onDelete,
		onToggleRead,
		onToggleFlag
	}: {
		thread: ThreadSummary;
		/** Row index in the current list (for shift+click ranges). */
		index: number;
		/** Keyboard cursor is on this row (j/k navigation). */
		cursor: boolean;
		/** This row is part of the bulk selection. */
		checked: boolean;
		/** The list's right-click menu or press-and-hold sheet is open for this
		 * row (highlight it). */
		menuOpen?: boolean;
		/** Toggle selection for this row; shift extends a range. */
		onToggleSelect: (index: number, shiftKey: boolean) => void;
		/** A touch/pen press-and-hold on this row (opens its action sheet). */
		onLongPress?: (index: number) => void;
		onArchive: (thread: ThreadSummary) => void;
		onDelete: (thread: ThreadSummary) => void;
		onToggleRead: (thread: ThreadSummary) => void;
		onToggleFlag: (thread: ThreadSummary) => void;
	} = $props();

	const tags = $derived(thread.tags ?? []);
	const unread = $derived(tags.includes('unread'));
	const flagged = $derived(tags.includes('flagged'));
	// Context-aware archive affordance: an inboxed thread archives; an already
	// archived one (visible in All Mail / search) moves back to the inbox. The
	// same onArchive handler covers both. Inboxness comes from the server's
	// computed `in_inbox` (correct for BOTH account kinds — mbsync is folder-
	// based and never carries an `inbox` tag). Fall back to the tags check only
	// when the field is absent (old server).
	const inInbox = $derived(thread.in_inbox ?? tags.includes('inbox'));
	// Notmuch separates multiple thread authors with `|`, but its summary output
	// does not consistently include whitespace around that separator.
	const authors = $derived(thread.authors.replace(/\s*\|\s*/g, ' | '));
	// A snoozed thread out of the inbox (All Mail, search) shows its wake-up
	// time in the time slot instead of its date.
	const snoozedUntil = $derived(!inInbox && thread.snoozed_until ? thread.snoozed_until : null);
	const snoozedTitle = $derived(snoozedUntil ? `Snoozed until ${fullDate(snoozedUntil)}` : '');

	// Thread size shown inside the sender cell as "Sender · 3".
	const count = $derived(thread.total ?? thread.matched ?? 1);
	const showCount = $derived((thread.matched ?? 0) > 1 || (thread.total ?? 0) > 1);

	// Snippet fills in lazily (fire-and-forget fetch after page load).
	const snippet = $derived(mail.snippets[thread.thread] ?? '');

	function open() {
		// Preserve the current list URL so the thread view can navigate back to it.
		goto(`/thread/${encodeURIComponent(thread.thread)}${page.url.search}`, {
			state: { threadMessageCount: count }
		});
	}

	// Mobile row tap: in bulk-select mode a tap toggles selection; otherwise it
	// opens the thread. (Desktop keeps its dedicated checkbox column + row-open.)
	function mobileClick() {
		if (ui.selectMode) {
			onToggleSelect(index, false);
		} else {
			open();
		}
	}

	function stop(e: Event) {
		e.stopPropagation();
	}

	// Checkbox click: toggle selection (never opens the thread). Shift extends a
	// range from the last checkbox interaction.
	function onCheckboxClick(e: MouseEvent) {
		// A swipe or hold that ended here already acted; its click must not toggle.
		if (consumePointerClick(e)) return;
		e.stopPropagation();
		e.preventDefault();
		onToggleSelect(index, e.shiftKey);
	}

	function onStarClick(e: MouseEvent) {
		if (consumePointerClick(e)) return;
		e.stopPropagation();
		e.preventDefault();
		onToggleFlag(thread);
	}

	// ---- swipe gestures (touch / pen, BOTH layouts) ---------------------------
	// Input capability decides interaction, width only decides layout: a touch
	// or pen pointer can swipe either row layout, a mouse never swipes (it gets
	// the hover toolbar + right-click menu instead). Swipe right (dx > 0) =
	// archive / move-to-inbox (context aware, same as the buttons). Swipe left =
	// select this row (the stacked layout also enters select mode, its only bulk
	// UI). We only claim the gesture once horizontal intent is clear
	// (|dx| > |dy| and |dx| > 12px) so vertical scrolling still works.
	// Committing suppresses the row-open click. No swiping in select mode.
	//
	// Taps differ by layout: the stacked row acts on pointerup (Android may
	// delay or drop the compatibility click), while the single-line row leaves
	// taps to the native click so its in-row checkbox and star keep working.
	//
	// Press-and-hold (touch/pen, both layouts, not in select mode): holding
	// still for LONG_PRESS_MS opens the row's action sheet via onLongPress.
	// Moving past CLAIM_PX in any direction first (a swipe or a scroll), or a
	// pointercancel, disarms it. Once it fires the rest of the gesture is inert:
	// no swipe, and the release neither opens nor toggles — its compatibility
	// click, if Android sends one at all, is swallowed like a swipe's. Chrome's
	// own long-press (contextmenu) can beat our timer on Android, where the
	// system long-press timeout is user-configurable; it fires the hold early
	// instead of showing anything native.
	const COMMIT_FRACTION = 0.35; // fraction of row width to commit
	const CLAIM_PX = 12; // horizontal travel before we claim the gesture
	const FLICK_VELOCITY = 0.5; // px/ms — a fast flick commits below the distance
	const OVERDRAG_RESISTANCE = 0.35; // rubber-band factor past the commit point
	const LONG_PRESS_MS = 480; // hold this long, within CLAIM_PX, for the action sheet

	let rowWidth = 0;
	let startX = 0;
	let startY = 0;
	let startT = 0;
	let pointerId: number | null = null;
	/** The tracked gesture started on the stacked (narrow) layout. */
	let gestureStacked = false;
	let claimed = $state(false); // horizontal gesture claimed (block scroll/click)
	let dragX = $state(0); // current visible translate
	// Touch/pen gestures already acted in pointerup. Browsers may then emit a
	// compatibility click (or omit it after a swipe), so consume the next
	// pointer-generated click without using a timing window.
	let ignoreNextPointerClick = false;
	/** Pending press-and-hold for the tracked gesture. */
	let longPressTimer: ReturnType<typeof setTimeout> | null = null;
	/** The tracked gesture already fired its press-and-hold; ignore the rest. */
	let longPressed = false;
	/** Pointer type of the last pointerdown, for contextmenu events that lack one. */
	let lastPointerType = '';

	// Direction the revealed action background represents, for color/icon.
	const swipingRight = $derived(dragX > 0); // archive side
	const dragActive = $derived(claimed && dragX !== 0);

	function resetDrag() {
		claimed = false;
		dragX = 0;
		pointerId = null;
		longPressed = false;
		cancelLongPress();
	}

	function cancelLongPress() {
		if (longPressTimer !== null) {
			clearTimeout(longPressTimer);
			longPressTimer = null;
		}
	}

	function fireLongPress() {
		const pending = longPressTimer !== null;
		cancelLongPress();
		if (!pending || pointerId === null || claimed || longPressed || ui.selectMode) return;
		longPressed = true;
		// Whatever the release does next — click or no click — it must not open
		// the row.
		ignoreNextPointerClick = true;
		try {
			navigator.vibrate?.(10);
		} catch {
			/* haptics are best-effort */
		}
		onLongPress?.(index);
	}

	// Chrome's touch long-press arrives as contextmenu: never show the native
	// menu / selection for a touch row, and let it fire the hold if it comes
	// first. Mouse right-clicks bubble on to the list's context menu.
	function onRowContextMenu(e: MouseEvent) {
		const type = (e as PointerEvent).pointerType || lastPointerType;
		if (!type || type === 'mouse') return;
		e.preventDefault();
		fireLongPress();
	}

	function onPointerDown(e: PointerEvent, stacked: boolean) {
		// A real mouse interaction never inherits a stale touch-click guard. Nor
		// does a single-line gesture: its taps rely on the native click, so a guard
		// left by an earlier swipe whose click never came must not eat this one.
		// (Stacked taps always consume their own click, so they keep the guard in
		// case Android delivers the previous click late.)
		if (e.pointerType === 'mouse' || !stacked) ignoreNextPointerClick = false;
		lastPointerType = e.pointerType;
		cancelLongPress();
		longPressed = false;
		if (e.pointerType === 'mouse') return;
		if (ui.selectMode) {
			// The single-line row has no select-mode tap semantics; native click.
			if (!stacked) return;
			// Selection-mode taps still run through pointerup, but cannot swipe.
			gestureStacked = true;
			pointerId = e.pointerId;
			startX = e.clientX;
			startY = e.clientY;
			claimed = false;
			dragX = 0;
			return;
		}
		gestureStacked = stacked;
		pointerId = e.pointerId;
		startX = e.clientX;
		startY = e.clientY;
		startT = e.timeStamp;
		claimed = false;
		dragX = 0;
		rowWidth = (e.currentTarget as HTMLElement).getBoundingClientRect().width || 1;
		if (onLongPress) longPressTimer = setTimeout(fireLongPress, LONG_PRESS_MS);
	}

	function onPointerMove(e: PointerEvent) {
		if (pointerId === null || e.pointerId !== pointerId) return;
		// After a press-and-hold the finger may drift; it must not swipe.
		if (longPressed) return;
		const dx = e.clientX - startX;
		const dy = e.clientY - startY;
		// Any real movement (swipe or scroll) means this isn't a hold.
		if (Math.abs(dx) > CLAIM_PX || Math.abs(dy) > CLAIM_PX) cancelLongPress();
		if (ui.selectMode) {
			// A scroll is not a tap. Record meaningful movement without claiming or
			// preventing it, so vertical list scrolling remains native.
			if (Math.abs(dx) > CLAIM_PX || Math.abs(dy) > CLAIM_PX) claimed = true;
			return;
		}
		if (!claimed) {
			// Vertical intent → bail so the list keeps scrolling.
			if (Math.abs(dy) > Math.abs(dx) && Math.abs(dy) > CLAIM_PX) {
				resetDrag();
				return;
			}
			if (Math.abs(dx) > CLAIM_PX && Math.abs(dx) > Math.abs(dy)) {
				claimed = true;
				try {
					(e.currentTarget as HTMLElement).setPointerCapture(pointerId);
				} catch {
					/* capture is best-effort */
				}
			} else {
				return;
			}
		}
		// Once claimed, follow the finger; past the commit distance the row
		// rubber-bands (diminishing movement) instead of freezing at a cap.
		const commit = rowWidth * COMMIT_FRACTION;
		const abs = Math.abs(dx);
		const eased = abs <= commit ? abs : commit + (abs - commit) * OVERDRAG_RESISTANCE;
		dragX = Math.sign(dx) * eased;
		e.preventDefault();
	}

	function onPointerUp(e: PointerEvent) {
		if (pointerId === null || e.pointerId !== pointerId) return;
		if (longPressed) {
			// The hold already acted (the sheet is up); the release does nothing.
			ignoreNextPointerClick = true;
			resetDrag();
			return;
		}
		if (ui.selectMode) {
			ignoreNextPointerClick = true;
			if (!claimed) mobileClick();
			resetDrag();
			return;
		}
		const dx = e.clientX - startX;
		const dt = Math.max(1, e.timeStamp - startT);
		const velocity = Math.abs(dx) / dt;
		const past = Math.abs(dx) >= rowWidth * COMMIT_FRACTION;
		const flick = velocity >= FLICK_VELOCITY && Math.abs(dx) > CLAIM_PX * 2;
		const committed = claimed && (past || flick);
		// A stacked tap acts right here, so its follow-up click must not repeat
		// it; any claimed swipe (committed or abandoned) must not open the row.
		if (gestureStacked || claimed) ignoreNextPointerClick = true;
		if (committed) {
			if (dx > 0) {
				onArchive(thread);
			} else {
				if (gestureStacked) ui.selectMode = true;
				if (!checked) onToggleSelect(index, false);
			}
		} else if (!claimed && gestureStacked) {
			// A true tap: act here, not in click, so delayed/missing compatibility
			// clicks cannot change whether one physical tap means one toggle.
			mobileClick();
		}
		resetDrag();
	}

	function onPointerCancel(e: PointerEvent) {
		if (pointerId !== null && e.pointerId === pointerId) resetDrag();
	}

	/** Swallow the compatibility click of a gesture pointerup already handled. */
	function consumePointerClick(e: MouseEvent): boolean {
		if (ignoreNextPointerClick && e.detail > 0) {
			ignoreNextPointerClick = false;
			e.preventDefault();
			e.stopPropagation();
			return true;
		}
		return false;
	}

	// Ordinary mouse clicks and keyboard-generated clicks act here.
	function onRowClick(e: MouseEvent) {
		if (consumePointerClick(e)) return;
		mobileClick();
	}

	function onLineClick(e: MouseEvent) {
		if (consumePointerClick(e)) return;
		open();
	}
</script>

<!-- Width picks the row LAYOUT (stacked below md, single-line from md); input
     capability picks the INTERACTION: swipe for touch/pen on either layout, a
     hover toolbar (and the list's right-click menu) for a mouse on either. The
     wrapper clips the swipe backgrounds revealed as a row slides. -->
<div class="group/row relative overflow-hidden" data-row-index={index}>
	<!-- Swipe action backgrounds (behind the row). Left edge = archive tone
	     (shown on right-swipe); right edge = selection tone (left-swipe). Only
	     the relevant side is visible while dragging. -->
	{#if dragActive}
		<div class="pointer-events-none absolute inset-0 flex items-center justify-between">
			<div
				class="flex h-full items-center gap-2 bg-primary px-4 text-primary-foreground transition-opacity"
				style="opacity: {swipingRight ? 1 : 0}"
			>
				{#if inInbox}
					<Archive class="size-5" />
				{:else}
					<ArchiveRestore class="size-5" />
				{/if}
				<span class="text-sm font-medium">{inInbox ? 'Archive' : 'To inbox'}</span>
			</div>
			<div
				class="ml-auto flex h-full items-center gap-2 bg-primary px-4 text-primary-foreground transition-opacity"
				style="opacity: {swipingRight ? 0 : 1}"
			>
				<span class="text-sm font-medium">Select</span>
				<Check class="size-5" />
			</div>
		</div>
	{/if}

	<!-- ============ STACKED ROW (below md): 3-line block ============ -->
	<!-- Layout per Mobile v1 prototype. -->
	<div class="relative md:hidden">
		<button
			type="button"
			onclick={onRowClick}
			onpointerdown={(e) => onPointerDown(e, true)}
			onpointermove={onPointerMove}
			onpointerup={onPointerUp}
			onpointercancel={onPointerCancel}
			oncontextmenu={onRowContextMenu}
			style={dragActive
				? `transform: translateX(${dragX}px)`
				: 'transform: translateX(0); transition: transform 0.18s ease'}
			class={cn(
				'relative flex w-full touch-pan-y items-start gap-3 border-l-2 border-transparent bg-background py-[11px] pr-4 pl-[14px] text-left transition-colors',
				'hover:bg-accent/60 select-none [-webkit-touch-callout:none]',
				unread && 'border-l-primary bg-accent/50',
				menuOpen && 'bg-accent/60',
				checked && 'bg-primary/10 ring-1 ring-primary/35 ring-inset',
				cursor && 'ring-1 ring-ring ring-inset'
			)}
			aria-current={cursor ? 'true' : undefined}
			aria-pressed={ui.selectMode ? checked : undefined}
		>
		<span class="flex min-w-0 flex-1 flex-col gap-[3px]">
		<div class="flex items-baseline gap-2">
			<span
				class={cn(
					'min-w-0 flex-1 truncate text-sm',
					unread ? 'font-semibold text-foreground' : 'text-foreground/[0.82]'
				)}
			>
				{authors}{#if showCount}<span class="text-muted-foreground">{` · ${count}`}</span>{/if}
			</span>
			{#if flagged}
				<Star class="size-[13px] shrink-0 self-center fill-amber-400 text-amber-500" />
			{/if}
			{#if snoozedUntil}
				<span
					class="flex shrink-0 items-center gap-1 self-center text-xs whitespace-nowrap text-muted-foreground tabular-nums"
					title={snoozedTitle}
					data-snoozed
				>
					<Clock class="size-3" aria-hidden="true" />
					{wakeTime(snoozedUntil, { compact: true })}
				</span>
			{:else}
				<time
					class={cn(
						'shrink-0 text-xs whitespace-nowrap tabular-nums',
						unread ? 'font-semibold text-foreground' : 'text-muted-foreground'
					)}
					title={fullDate(thread.timestamp)}
					datetime={new Date(thread.timestamp * 1000).toISOString()}
				>
					{listTime(thread.timestamp) || thread.date_relative}
				</time>
			{/if}
		</div>
		<div
			class={cn(
				'truncate text-[13px]',
				unread ? 'font-semibold text-foreground' : 'text-foreground'
			)}
		>
			{thread.subject || '(no subject)'}
		</div>
		{#if snippet}
			<div class="truncate text-[12.5px] text-muted-foreground">{snippet}</div>
		{/if}
		</span>
		</button>
	</div>

	<!-- ============ SINGLE-LINE ROW (md and up): 40px ============ -->
	<button
		type="button"
		onclick={onLineClick}
		onpointerdown={(e) => onPointerDown(e, false)}
		onpointermove={onPointerMove}
		onpointerup={onPointerUp}
		onpointercancel={onPointerCancel}
		oncontextmenu={onRowContextMenu}
		style={dragActive
			? `transform: translateX(${dragX}px)`
			: 'transform: translateX(0); transition: transform 0.18s ease'}
		class={cn(
			'relative hidden h-10 w-full touch-pan-y items-center gap-2.5 border-l-2 border-transparent pr-3.5 pl-3 text-left transition-colors md:flex',
			'hover:bg-accent/60 select-none [-webkit-touch-callout:none]',
			dragActive && 'bg-background',
			unread && 'border-l-primary bg-accent/50',
			menuOpen && 'bg-accent/60',
			checked && 'bg-accent/70',
			cursor && 'ring-1 ring-ring ring-inset'
		)}
		aria-current={cursor ? 'true' : undefined}
	>
		<!-- Checkbox: always visible, left in-row control. -->
		<!-- svelte-ignore a11y_click_events_have_key_events, a11y_no_static_element_interactions -->
		<span role="presentation" onclick={onCheckboxClick} class="flex shrink-0 items-center">
			<Checkbox
				{checked}
				tabindex={-1}
				aria-label={checked ? 'Deselect thread' : 'Select thread'}
				class="pointer-events-none size-[15px]"
			/>
		</span>

		<!-- Star: in-row flag toggle. Muted outline; flagged = amber. -->
		<!-- svelte-ignore a11y_click_events_have_key_events, a11y_no_static_element_interactions -->
		<span
			role="button"
			tabindex="-1"
			aria-label={flagged ? 'Unflag' : 'Flag'}
			title={flagged ? 'Unflag' : 'Flag'}
			onclick={onStarClick}
			class="flex shrink-0 items-center text-muted-foreground"
		>
			<Star
				class={cn('size-[15px]', flagged && 'fill-amber-400 text-amber-500')}
			/>
		</span>

		<!-- Sender cell (fixed 168px, truncate). -->
		<span
			class={cn(
				'w-[168px] shrink-0 truncate text-[13px]',
				unread ? 'font-semibold text-foreground' : 'text-foreground/[0.82]'
			)}
		>
			{authors}{#if showCount}<span class="text-muted-foreground">{` · ${count}`}</span>{/if}
		</span>

		<!-- Subject + snippet: single truncating line. -->
		<span class="min-w-0 flex-1 truncate text-[13px]">
			<span class={cn(unread ? 'font-semibold text-foreground' : 'text-foreground')}>
				{thread.subject || '(no subject)'}
			</span>{#if snippet}<span class="text-muted-foreground">{` — ${snippet}`}</span>{/if}
		</span>

		<!-- Time (fixed 56px, right); a snoozed thread's wake-up time instead,
		     a little wider so "Fri 11:50 AM" fits beside its clock. -->
		{#if snoozedUntil}
			<span
				class="flex w-24 shrink-0 items-center justify-end gap-1 text-xs whitespace-nowrap text-muted-foreground tabular-nums"
				title={snoozedTitle}
				data-snoozed
			>
				<Clock class="size-3 shrink-0" aria-hidden="true" />
				<span class="truncate">{wakeTime(snoozedUntil, { compact: true })}</span>
			</span>
		{:else}
			<time
				class={cn(
					'w-20 shrink-0 text-right text-xs whitespace-nowrap tabular-nums',
					unread ? 'font-semibold text-foreground' : 'text-muted-foreground'
				)}
				title={fullDate(thread.timestamp)}
				datetime={new Date(thread.timestamp * 1000).toISOString()}
			>
				{listTime(thread.timestamp) || thread.date_relative}
			</time>
		{/if}
	</button>

	<!-- Hover actions: archive, delete, toggle-read, overlaid on the time.
	     Shown for a mouse at ANY width (`mouse:` = hover-capable fine pointer),
	     never for touch — so a half-width tiling window keeps them. Monochrome;
	     `invisible` until hover so the hidden buttons are neither clickable nor
	     exposed. Hidden in select mode and mid-swipe. -->
	{#if !ui.selectMode && !dragActive}
	<div
		class={cn(
			'invisible absolute top-[7px] right-3 hidden items-center gap-0.5 rounded-md bg-accent p-0.5 opacity-0 transition-[opacity,visibility] md:top-1/2 md:right-2 md:-translate-y-1/2',
			'mouse:flex group-hover/row:visible group-hover/row:opacity-100'
		)}
		data-row-actions
	>
		<Button
			variant="ghost"
			size="icon-xs"
			aria-label={inInbox ? 'Archive' : 'Move to inbox'}
			title={inInbox ? 'Archive' : 'Move to inbox'}
			onclick={(e) => {
				stop(e);
				onArchive(thread);
			}}
		>
			{#if inInbox}
				<Archive class="size-4" />
			{:else}
				<ArchiveRestore class="size-4" />
			{/if}
		</Button>

		<Button
			variant="ghost"
			size="icon-xs"
			aria-label="Delete"
			title="Delete"
			onclick={(e) => {
				stop(e);
				onDelete(thread);
			}}
		>
			<Trash2 class="size-4" />
		</Button>

		<Button
			variant="ghost"
			size="icon-xs"
			aria-label={unread ? 'Mark read' : 'Mark unread'}
			title={unread ? 'Mark read' : 'Mark unread'}
			onclick={(e) => {
				stop(e);
				onToggleRead(thread);
			}}
		>
			{#if unread}
				<MailOpen class="size-4" />
			{:else}
				<Mail class="size-4" />
			{/if}
		</Button>
	</div>
	{/if}
</div>
