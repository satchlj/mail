<script lang="ts">
	// Thread view. Loads a thread by notmuch id, renders its messages as
	// collapsible cards, and wires topbar + keyboard actions (archive, snooze,
	// flag, mark-unread, reply/forward). Marks unread messages read after 300ms.
	import { onMount, tick } from 'svelte';
	import { goto } from '$app/navigation';
	import { page } from '$app/state';
	import { api, ApiError } from '#lib/api.ts';
	import type { Message, Thread, ThreadSummary } from '#lib/types.ts';
	import { mail } from '#lib/stores/mail.svelte.ts';
	import { onThreadAction, type ThreadAction } from '#lib/keyboard.ts';
	import { Button } from '#lib/components/ui/button/index.ts';
	import { Skeleton } from '#lib/components/ui/skeleton/index.ts';
	import * as Tooltip from '#lib/components/ui/tooltip/index.ts';
	import * as DropdownMenu from '#lib/components/ui/dropdown-menu/index.ts';
	import MessageCard from '#lib/components/app/MessageCard.svelte';
	import ExportSubmenu from '#lib/components/app/ExportSubmenu.svelte';
	import { toast } from '#lib/toast.ts';
	import ArrowLeft from '@lucide/svelte/icons/arrow-left';
	import Archive from '@lucide/svelte/icons/archive';
	import ArchiveRestore from '@lucide/svelte/icons/archive-restore';
	import Trash2 from '@lucide/svelte/icons/trash-2';
	import Star from '@lucide/svelte/icons/star';
	import MailOpen from '@lucide/svelte/icons/mail-open';
	import EllipsisVertical from '@lucide/svelte/icons/ellipsis-vertical';
	import RefreshCw from '@lucide/svelte/icons/refresh-cw';
	import OctagonAlert from '@lucide/svelte/icons/octagon-alert';
	import MailCheck from '@lucide/svelte/icons/mail-check';
	import Ban from '@lucide/svelte/icons/ban';
	import Clock from '@lucide/svelte/icons/clock';
	import BlockSenderDialog from '#lib/components/app/BlockSenderDialog.svelte';
	import SnoozePicker from '#lib/components/app/SnoozePicker.svelte';
	import { fullDate, wakeTime } from '#lib/format.ts';
	import { snoozedToast } from '#lib/snooze.ts';

	const threadId = $derived(page.params.id ?? '');

	let thread = $state<Thread | null>(null);
	let loading = $state(true);
	let error = $state<string | null>(null);
	// Which message ids are currently expanded.
	let expandedSet = $state<Set<string>>(new Set());
	// Root element of each rendered MessageCard (index-aligned with `messages`),
	// so we can scroll the first-expanded card near the top after a thread loads.
	let cardEls = $state<(HTMLElement | null)[]>([]);
	// Optimistic flagged state for the whole-thread star toggle in the topbar.
	let threadFlagged = $state(false);

	const messages = $derived(thread?.messages ?? []);
	function validMessageCount(value: unknown): number | null {
		return typeof value === 'number' && Number.isInteger(value) && value > 0 ? value : null;
	}
	// List and search results already know the full thread total. Navigation state
	// carries it across the route transition; the retained list store covers old
	// callers that did not pass state. Direct/deep links retain a neutral fallback.
	const skeletonMessageCount = $derived(
		validMessageCount(page.state.threadMessageCount) ??
			validMessageCount(mail.threads.find((row) => row.thread === threadId)?.total) ??
			3
	);
	const subject = $derived(
		messages.find((m) => m.subject)?.subject ?? messages[0]?.subject ?? '(no subject)'
	);
	const allIds = $derived(messages.map((m) => m.id));
	// Context-aware archive: an inboxed thread archives; an already-archived one
	// (opened from All Mail / search) moves back to inbox. Inboxness comes from
	// the server's computed `in_inbox` (correct for BOTH account kinds — mbsync
	// is folder-based and never carries an `inbox` tag). Fall back to the tags
	// check only when the field is absent (old server).
	const inInbox = $derived(thread?.in_inbox ?? messages.some((m) => m.tags.includes('inbox')));
	// Already spam: opened from the Spam folder (the list's URL params ride
	// along), or a lieer message carries the `spam` tag. mbsync Junk is
	// folder-based, so only the view can tell for it.
	const isSpam = $derived(mail.inSpamView || messages.some((m) => m.tags.includes('spam')));
	// Wake-up time while snoozed (opened from All Mail / search). A snoozed
	// thread is out of the inbox, so an inboxed one isn't shown as snoozed.
	const snoozedUntil = $derived(!inInbox && thread?.snoozed_until ? thread.snoozed_until : null);

	/** Default expansion: unread messages and the last message are open. */
	function defaultExpanded(msgs: Message[]): Set<string> {
		const set = new Set<string>();
		msgs.forEach((m, i) => {
			if (m.tags.includes('unread') || i === msgs.length - 1) set.add(m.id);
		});
		// Always have at least one open.
		if (set.size === 0 && msgs.length) set.add(msgs[msgs.length - 1].id);
		return set;
	}

	async function load(id: string) {
		loading = true;
		error = null;
		try {
			const t = await api.thread(id);
			thread = t;
			expandedSet = defaultExpanded(t.messages);
			threadFlagged = t.messages.some((m) => m.tags.includes('flagged'));
			scheduleMarkRead(id, t.messages);
		} catch (e) {
			thread = null;
			error = e instanceof ApiError ? e.detail : 'Failed to load thread';
		} finally {
			loading = false;
			// After the cards render, bring the FIRST expanded card's header near
			// the top of the <main> scroll container. The layout's afterNavigate
			// resets that container to 0 on entry, so on a long thread the default
			// (unread + last open) would otherwise leave the reader at the very top
			// above a stack of collapsed cards. scroll-margin-top on the card clears
			// the sticky mobile topbar; scrollIntoView is a no-op when it fits.
			await tick();
			scrollToFirstExpanded();
		}
	}

	function scrollToFirstExpanded() {
		if (!thread) return;
		const i = messages.findIndex((m) => expandedSet.has(m.id));
		if (i === -1) return;
		cardEls[i]?.scrollIntoView({ block: 'start' });
	}

	// Reload when the route id changes.
	$effect(() => {
		const id = threadId;
		if (id) void load(id);
	});

	// ---- mark-as-read: 300ms after load, clear `unread` on this thread. ----
	let markReadTimer: ReturnType<typeof setTimeout> | null = null;
	function scheduleMarkRead(id: string, msgs: Message[]) {
		if (markReadTimer) clearTimeout(markReadTimer);
		const unreadIds = msgs.filter((m) => m.tags.includes('unread')).map((m) => m.id);
		if (unreadIds.length === 0) return;
		markReadTimer = setTimeout(async () => {
			markReadTimer = null;
			// Patch the list row retained underneath this route, so going Back shows
			// it read immediately and both unread counters move with it.
			mail.beginUnreadMutation();
			const previous = mail.patchUnread([id], false);
			if (thread?.thread_id === id) {
				thread = {
					...thread,
					messages: thread.messages.map((m) =>
						unreadIds.includes(m.id)
							? { ...m, tags: m.tags.filter((tag) => tag !== 'unread') }
							: m
					)
				};
			}
			try {
				await api.tag(unreadIds, { remove: ['unread'] });
			} catch {
				mail.restoreUnread(previous);
				if (thread?.thread_id === id) {
					thread = {
						...thread,
						messages: thread.messages.map((m) =>
							unreadIds.includes(m.id) && !m.tags.includes('unread')
								? { ...m, tags: [...m.tags, 'unread'] }
								: m
						)
					};
				}
			} finally {
				mail.endUnreadMutation();
			}
		}, 300);
	}

	function toggleCard(id: string) {
		const next = new Set(expandedSet);
		if (next.has(id)) next.delete(id);
		else next.add(id);
		expandedSet = next;
	}

	// ---- navigation ----
	function goBack() {
		// Prefer real history back so the list's scroll/query is preserved.
		if (typeof history !== 'undefined' && history.length > 1) {
			history.back();
		} else {
			void goto('/');
		}
	}

	// ---- topbar / keyboard actions ----
	let archiving = $state(false);
	async function archiveThread() {
		if (archiving || allIds.length === 0) return;
		archiving = true;
		const id = threadId;
		const archived = inInbox; // capture before the request
		// Archive is optimistic everywhere else in the app; the thread page must
		// participate in the same transaction. This updates the retained list row
		// and unread counts now, while the server request may wait behind mail-sync.
		if (markReadTimer) {
			clearTimeout(markReadTimer);
			markReadTimer = null;
		}
		const affected = mail.applyArchive([id], archived);
		try {
			await (archived ? api.archive(allIds) : api.unarchive(allIds));
			mail.settleArchive([id]);
			void mail.refreshUnreadCounts();
			goBack();
		} catch (e) {
			mail.revertArchive(affected);
			toast.error(
				e instanceof ApiError ? e.detail : archived ? 'Failed to archive' : 'Failed to move to inbox'
			);
			archiving = false;
		}
	}

	// Snooze: archive's transaction plus a wake-up time, then back to the list
	// with an Undo (an un-archive, which also cancels the snooze). Not offered
	// for spam — waking it would put spam in the inbox.
	let snoozeOpen = $state(false);
	function openSnooze() {
		if (!isSpam && !archiving && allIds.length > 0) snoozeOpen = true;
	}

	async function snoozeThread(until: number) {
		if (archiving || allIds.length === 0) return;
		archiving = true;
		const id = threadId;
		const target = { ids: allIds };
		if (markReadTimer) {
			clearTimeout(markReadTimer);
			markReadTimer = null;
		}
		const affected = mail.applyArchive([id], true, until);
		try {
			await api.snooze(target, until);
			mail.settleArchive([id]);
			void mail.refreshUnreadCounts();
			goBack();
			snoozedToast(affected, until, target);
		} catch (e) {
			mail.revertArchive(affected);
			toast.error(e instanceof ApiError ? e.detail : 'Failed to snooze');
			archiving = false;
		}
	}

	// Report spam / Not spam: the same optimistic transaction as archive (the
	// retained list row and unread counts move now), then back to the list with
	// an Undo that sends the opposite move.
	let spamming = $state(false);
	async function toggleSpam() {
		if (spamming || allIds.length === 0) return;
		spamming = true;
		const id = threadId;
		const ids = allIds;
		const toSpam = !isSpam;
		if (markReadTimer) {
			clearTimeout(markReadTimer);
			markReadTimer = null;
		}
		const affected = mail.applySpam([id], toSpam);
		try {
			await (toSpam ? api.spam({ ids }) : api.notspam({ ids }));
			mail.settleSpam([id]);
			void mail.refreshUnreadCounts();
			goBack();
			toast.success(toSpam ? 'Reported as spam' : 'Moved to Inbox', {
				action: {
					label: 'Undo',
					onClick: () => void undoSpam(affected, ids, toSpam)
				}
			});
		} catch (e) {
			mail.revertSpam(affected);
			toast.error(
				e instanceof ApiError ? e.detail : toSpam ? 'Failed to report spam' : 'Failed to move to Inbox'
			);
			spamming = false;
		}
	}

	async function undoSpam(
		affected: { thread: ThreadSummary; index: number }[],
		ids: string[],
		wasToSpam: boolean
	) {
		for (const a of affected) mail.restoreThread(a.thread, a.index);
		try {
			await (wasToSpam ? api.notspam({ ids }) : api.spam({ ids }));
		} catch (e) {
			mail.removeThreads(affected.map((a) => a.thread.thread));
			toast.error('Failed to undo', {
				description: e instanceof ApiError ? e.detail : undefined
			});
		}
		void mail.refresh({ silent: true });
		void mail.refreshUnreadCounts();
	}

	let blockOpen = $state(false);

	let deleting = $state(false);
	async function deleteThread() {
		if (deleting || allIds.length === 0) return;
		deleting = true;
		const id = threadId;
		try {
			await api.trash(allIds);
			mail.removeThreads([id]);
			void mail.refreshUnreadCounts();
			goBack();
		} catch (e) {
			toast.error(e instanceof ApiError ? e.detail : 'Failed to delete');
			deleting = false;
		}
	}

	async function toggleThreadFlag() {
		if (allIds.length === 0) return;
		const next = !threadFlagged;
		threadFlagged = next; // optimistic
		try {
			await api.tag(allIds, next ? { add: ['flagged'] } : { remove: ['flagged'] });
			// Keep child cards in sync via the local tag mirror on next render.
			if (thread) {
				for (const m of thread.messages) {
					if (next) {
						if (!m.tags.includes('flagged')) m.tags = [...m.tags, 'flagged'];
					} else {
						m.tags = m.tags.filter((t) => t !== 'flagged');
					}
				}
				thread = { ...thread };
			}
		} catch (e) {
			threadFlagged = !next; // rollback
			toast.error(e instanceof ApiError ? e.detail : 'Failed to update flag');
		}
	}

	async function markUnread() {
		if (allIds.length === 0) return;
		// Cancel any pending auto mark-read so it can't undo this.
		if (markReadTimer) {
			clearTimeout(markReadTimer);
			markReadTimer = null;
		}
		mail.beginUnreadMutation();
		const previous = mail.patchUnread([threadId], true);
		const oldTags = new Map(messages.map((m) => [m.id, m.tags]));
		if (thread) {
			thread = {
				...thread,
				messages: thread.messages.map((m) =>
					m.tags.includes('unread') ? m : { ...m, tags: [...m.tags, 'unread'] }
				)
			};
		}
		try {
			await api.tag(allIds, { add: ['unread'] });
			goBack();
		} catch (e) {
			mail.restoreUnread(previous);
			if (thread) {
				thread = {
					...thread,
					messages: thread.messages.map((m) => ({ ...m, tags: oldTags.get(m.id) ?? m.tags }))
				};
			}
			toast.error(e instanceof ApiError ? e.detail : 'Failed to mark unread');
		} finally {
			mail.endUnreadMutation();
		}
	}

	function lastMessage(): Message | undefined {
		return messages[messages.length - 1];
	}
	function reply() {
		const target = lastMessage();
		if (target) void goto(`/compose?reply=${encodeURIComponent(target.id)}`);
	}
	function replyAll() {
		const target = lastMessage();
		if (target) void goto(`/compose?reply=${encodeURIComponent(target.id)}&all=1`);
	}
	function forward() {
		const target = lastMessage();
		if (target) void goto(`/compose?forward=${encodeURIComponent(target.id)}`);
	}

	// ---- keyboard wiring ----
	// The global thread-scope shortcut set (u/e/r/a/f/m/s) is registered by
	// keyboard.ts and drives the onThreadAction bus. We DON'T register our own
	// duplicate rows here — that would create shadow-racing registry entries
	// (findShortcut returns the first scope match). The page reacts purely via
	// the bus below; `open` (bound to `u`/Escape in thread scope) = back to list.
	onMount(() => {
		// The keyboard agent's bus may be a stub or evolve — subscribe defensively
		// so a missing/renamed export can't crash the page mount.
		let unsub: (() => void) | undefined;
		try {
			if (typeof onThreadAction === 'function') {
				unsub = onThreadAction((action: ThreadAction) => {
					switch (action) {
						case 'open':
							// Thread scope defines `open` as back-to-list (u / Escape).
							goBack();
							break;
						case 'archive':
							void archiveThread();
							break;
						case 'snooze':
							openSnooze();
							break;
						case 'delete':
							void deleteThread();
							break;
						case 'toggleRead':
							void markUnread();
							break;
						case 'toggleFlag':
							void toggleThreadFlag();
							break;
						case 'reply':
							reply();
							break;
						case 'replyAll':
							replyAll();
							break;
						case 'forward':
							forward();
							break;
						case 'spam':
							void toggleSpam();
							break;
						default:
							break;
					}
				});
			}
		} catch {
			// bus unavailable — page still functions; keys are global.
		}

		return () => {
			unsub?.();
			if (markReadTimer) clearTimeout(markReadTimer);
		};
	});

	function retry() {
		if (threadId) void load(threadId);
	}
</script>

<svelte:head>
	<title>{loading ? 'Loading…' : subject}</title>
</svelte:head>

<div class="mx-auto flex w-full max-w-3xl flex-col">
	<!-- ============ MOBILE topbar + serif subject (below md) ============ -->
	<!-- Per Mobile v1 prototype: back · spacer · archive · star · overflow. The
	     subject is NOT in the bar; it sits in its own serif block beneath. -->
	<div
		class="sticky top-0 z-30 flex h-[52px] items-center gap-0.5 border-b bg-background px-2 md:hidden"
	>
		<Button variant="ghost" size="icon" onclick={goBack} aria-label="Back">
			<ArrowLeft class="size-5" />
		</Button>
		<div class="flex-1"></div>
		{#if !loading && thread}
			<Button
				variant="ghost"
				size="icon"
				onclick={archiveThread}
				disabled={archiving}
				aria-label={inInbox ? 'Archive' : 'Move to inbox'}
			>
				{#if inInbox}
					<Archive class="size-[19px]" />
				{:else}
					<ArchiveRestore class="size-[19px]" />
				{/if}
			</Button>
			{#if !isSpam}
				<Button
					variant="ghost"
					size="icon"
					onclick={openSnooze}
					disabled={archiving}
					aria-label="Snooze"
				>
					<Clock class="size-[19px]" />
				</Button>
			{/if}
			<Button
				variant="ghost"
				size="icon"
				onclick={toggleThreadFlag}
				aria-label={threadFlagged ? 'Unflag' : 'Flag'}
			>
				<Star class={threadFlagged ? 'size-[19px] fill-amber-400 text-amber-500' : 'size-[19px]'} />
			</Button>
			<DropdownMenu.Root>
				<DropdownMenu.Trigger>
					{#snippet child({ props })}
						<Button {...props} variant="ghost" size="icon" aria-label="More actions">
							<EllipsisVertical class="size-[19px]" />
						</Button>
					{/snippet}
				</DropdownMenu.Trigger>
				<DropdownMenu.Content align="end" class="w-48">
					<DropdownMenu.Item onSelect={markUnread}>
						<MailOpen class="size-4" />
						Mark unread
					</DropdownMenu.Item>
					{@render spamItems()}
					<ExportSubmenu kind="thread" id={threadId} title={subject} />
					<DropdownMenu.Separator />
					<DropdownMenu.Item onSelect={deleteThread} disabled={deleting} variant="destructive">
						<Trash2 class="size-4" />
						Delete
					</DropdownMenu.Item>
				</DropdownMenu.Content>
			</DropdownMenu.Root>
		{/if}
	</div>

	<!-- Spam + block entries, shared by the mobile and desktop overflow menus. -->
	<!-- Subtle wake-up note while snoozed (both layouts, near the subject). -->
	{#snippet snoozedNote()}
		<p
			class="mt-1.5 flex items-center gap-1.5 text-xs text-muted-foreground md:mt-0 md:shrink-0"
			title={snoozedUntil ? `Snoozed until ${fullDate(snoozedUntil)}` : undefined}
			data-snoozed
		>
			<Clock class="size-3.5" aria-hidden="true" />
			Snoozed until {snoozedUntil ? wakeTime(snoozedUntil) : ''}
		</p>
	{/snippet}

	{#snippet spamItems()}
		<DropdownMenu.Item onSelect={toggleSpam} disabled={spamming}>
			{#if isSpam}
				<MailCheck class="size-4" />
				Not spam
			{:else}
				<OctagonAlert class="size-4" />
				Report spam
			{/if}
			<DropdownMenu.Shortcut class="hidden md:inline">!</DropdownMenu.Shortcut>
		</DropdownMenu.Item>
		<DropdownMenu.Item onSelect={() => (blockOpen = true)}>
			<Ban class="size-4" />
			Block sender…
		</DropdownMenu.Item>
	{/snippet}
	{#if !loading && thread}
		<div class="border-b px-[18px] pt-4 pb-3 md:hidden">
			<h1 class="font-serif text-[20px] leading-[1.28] font-medium" title={subject}>{subject}</h1>
			{#if snoozedUntil}
				{@render snoozedNote()}
			{/if}
		</div>
	{/if}

	<!-- ============ DESKTOP topbar (md and up) — UNCHANGED ============ -->
	<!-- In-flow topbar: scrolls away with the thread content (not sticky). -->
	<div
		class="hidden items-center gap-2 border-b bg-background px-3 py-2 md:flex"
	>
		<Tooltip.Root>
			<Tooltip.Trigger>
				{#snippet child({ props })}
					<Button {...props} variant="ghost" size="icon" onclick={goBack} aria-label="Back">
						<ArrowLeft class="size-4" />
					</Button>
				{/snippet}
			</Tooltip.Trigger>
			<Tooltip.Content side="bottom">Back <kbd class="ml-1 opacity-70">u</kbd></Tooltip.Content>
		</Tooltip.Root>
		<h1
			class="min-w-0 flex-1 truncate font-serif text-[19px] font-medium"
			title={loading ? undefined : subject}
		>
			{#if loading}
				<Skeleton class="h-6 w-2/3" />
			{:else}
				{subject}
			{/if}
		</h1>
		{#if !loading && snoozedUntil}
			{@render snoozedNote()}
		{/if}
		{#if !loading && thread}
			<Tooltip.Root>
				<Tooltip.Trigger>
					{#snippet child({ props })}
						<Button
							{...props}
							variant="ghost"
							size="icon"
							onclick={archiveThread}
							disabled={archiving}
							aria-label={inInbox ? 'Archive' : 'Move to inbox'}
						>
							{#if inInbox}
								<Archive class="size-4" />
							{:else}
								<ArchiveRestore class="size-4" />
							{/if}
						</Button>
					{/snippet}
				</Tooltip.Trigger>
				<Tooltip.Content side="bottom">
					{inInbox ? 'Archive' : 'Move to inbox'} <kbd class="ml-1 opacity-70">e</kbd>
				</Tooltip.Content>
			</Tooltip.Root>
			{#if !isSpam}
				<Tooltip.Root>
					<Tooltip.Trigger>
						{#snippet child({ props })}
							<Button
								{...props}
								variant="ghost"
								size="icon"
								onclick={openSnooze}
								disabled={archiving}
								aria-label="Snooze"
							>
								<Clock class="size-4" />
							</Button>
						{/snippet}
					</Tooltip.Trigger>
					<Tooltip.Content side="bottom">Snooze <kbd class="ml-1 opacity-70">b</kbd></Tooltip.Content>
				</Tooltip.Root>
			{/if}
			<Tooltip.Root>
				<Tooltip.Trigger>
					{#snippet child({ props })}
						<Button
							{...props}
							variant="ghost"
							size="icon"
							onclick={deleteThread}
							disabled={deleting}
							aria-label="Delete"
						>
							<Trash2 class="size-4" />
						</Button>
					{/snippet}
				</Tooltip.Trigger>
				<Tooltip.Content side="bottom">Delete <kbd class="ml-1 opacity-70">#</kbd></Tooltip.Content>
			</Tooltip.Root>
			<Tooltip.Root>
				<Tooltip.Trigger>
					{#snippet child({ props })}
						<Button
							{...props}
							variant="ghost"
							size="icon"
							onclick={toggleThreadFlag}
							aria-label={threadFlagged ? 'Unflag' : 'Flag'}
						>
							<Star class={threadFlagged ? 'size-4 fill-amber-400 text-amber-500' : 'size-4'} />
						</Button>
					{/snippet}
				</Tooltip.Trigger>
				<Tooltip.Content side="bottom">
					{threadFlagged ? 'Unflag' : 'Flag'} <kbd class="ml-1 opacity-70">s</kbd>
				</Tooltip.Content>
			</Tooltip.Root>
			<Tooltip.Root>
				<Tooltip.Trigger>
					{#snippet child({ props })}
						<Button
							{...props}
							variant="ghost"
							size="icon"
							onclick={markUnread}
							aria-label="Mark unread"
						>
							<MailOpen class="size-4" />
						</Button>
					{/snippet}
				</Tooltip.Trigger>
				<Tooltip.Content side="bottom">Mark unread <kbd class="ml-1 opacity-70">m</kbd></Tooltip.Content>
			</Tooltip.Root>
			<DropdownMenu.Root>
				<DropdownMenu.Trigger>
					{#snippet child({ props })}
						<Button {...props} variant="ghost" size="icon" aria-label="More actions">
							<EllipsisVertical class="size-4" />
						</Button>
					{/snippet}
				</DropdownMenu.Trigger>
				<DropdownMenu.Content align="end" class="w-48">
					{@render spamItems()}
					<DropdownMenu.Separator />
					<ExportSubmenu kind="thread" id={threadId} title={subject} />
				</DropdownMenu.Content>
			</DropdownMenu.Root>
		{/if}
	</div>

	<!-- Body. Loaded messages sit flush beneath the subject divider; only the
	     empty/loading states keep the old inset. -->
	<div class="pb-4 md:pb-0">
		{#if loading}
			<div class="flex flex-col gap-4 p-4">
				{#each Array(skeletonMessageCount) as _, i (i)}
					<div class="flex flex-col gap-3 rounded-lg border p-4" data-thread-skeleton>
						<div class="flex items-center gap-3">
							<Skeleton class="size-9 rounded-full" />
							<div class="flex flex-1 flex-col gap-2">
								<Skeleton class="h-3.5 w-1/3" />
								<Skeleton class="h-3 w-1/4" />
							</div>
						</div>
						<Skeleton class="h-3 w-full" />
						<Skeleton class="h-3 w-5/6" />
					</div>
				{/each}
			</div>
		{:else if error}
			<div class="p-4">
				<div
					class="flex flex-col items-center gap-3 rounded-lg border border-dashed py-16 text-center"
				>
					<p class="text-sm text-muted-foreground">{error}</p>
					<Button variant="outline" size="sm" onclick={retry}>
						<RefreshCw class="size-4" />
						Retry
					</Button>
				</div>
			</div>
		{:else if messages.length === 0}
			<div class="p-4">
				<div
					class="flex flex-col items-center gap-2 rounded-lg border border-dashed py-16 text-center"
				>
					<p class="text-sm text-muted-foreground">This thread is empty.</p>
					<Button variant="outline" size="sm" onclick={goBack}>Back to list</Button>
				</div>
			</div>
		{:else}
			<!-- The message stack deliberately has no enclosing card. This removes
			     the intermediate outline between the page and the email body, while
			     divide-y still separates multi-message threads. -->
			<div class="divide-y">
				{#each messages as message, i (message.id)}
					<MessageCard
						{message}
						expanded={expandedSet.has(message.id)}
						onToggle={toggleCard}
						onRoot={(el) => (cardEls[i] = el)}
					/>
				{/each}
			</div>
		{/if}
	</div>
</div>

<SnoozePicker bind:open={snoozeOpen} onPick={(until) => void snoozeThread(until)} />

<BlockSenderDialog
	bind:open={blockOpen}
	threadId={threadId}
	{thread}
	alreadySpam={isSpam}
	onReportSpam={() => void toggleSpam()}
/>
