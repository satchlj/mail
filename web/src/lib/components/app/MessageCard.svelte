<script module lang="ts">
	import { api as contactsApi } from '#lib/api.ts';

	// Module-scope caches shared across every MessageCard instance so contacts
	// availability and per-address lookups are each probed once per session.
	const savedCache = new Map<string, boolean>();
	let contactsAvailablePromise: Promise<boolean> | null = null;

	function isContactsAvailable(): Promise<boolean> {
		if (!contactsAvailablePromise) {
			contactsAvailablePromise = contactsApi
				.contactsStatus()
				.then((s) => s.available !== false)
				.catch(() => false);
		}
		return contactsAvailablePromise;
	}
</script>

<script lang="ts">
	// One message inside a thread. Collapsed = single header row + preview.
	// Expanded = full header details, body (HTML in an EmailFrame, else
	// linkified plaintext), attachments, and per-message reply actions.
	import { goto } from '$app/navigation';
	import { tick } from 'svelte';
	import type { Message } from '#lib/types.ts';
	import { accounts } from '#lib/stores/accounts.svelte.ts';
	import { api, ApiError } from '#lib/api.ts';
	import { isNativeAndroid } from '#lib/native-auth.svelte.ts';
	import { parseAddress, parseAddressList, listTime, messageTime, fullDate } from '#lib/format.ts';
	import { splitTrailingQuote } from '#lib/quote.ts';
	import { cn } from '#lib/utils.ts';
	import * as Avatar from '#lib/components/ui/avatar/index.ts';
	import * as Dialog from '#lib/components/ui/dialog/index.ts';
	import * as DropdownMenu from '#lib/components/ui/dropdown-menu/index.ts';
	import { Button } from '#lib/components/ui/button/index.ts';
	import { Input } from '#lib/components/ui/input/index.ts';
	import { Label } from '#lib/components/ui/label/index.ts';
	import EmailFrame from './EmailFrame.svelte';
	import AttachmentChip from './AttachmentChip.svelte';
	import UnsubscribeButton from './UnsubscribeButton.svelte';
	import ExportSubmenu from './ExportSubmenu.svelte';
	import { toast } from '#lib/toast.ts';
	import Star from '@lucide/svelte/icons/star';
	import Paperclip from '@lucide/svelte/icons/paperclip';
	import Reply from '@lucide/svelte/icons/reply';
	import ReplyAll from '@lucide/svelte/icons/reply-all';
	import Forward from '@lucide/svelte/icons/forward';
	import Pencil from '@lucide/svelte/icons/pencil';
	import ChevronDown from '@lucide/svelte/icons/chevron-down';
	import UserRoundPlus from '@lucide/svelte/icons/user-round-plus';
	import Loader from '@lucide/svelte/icons/loader-circle';
	import EllipsisVertical from '@lucide/svelte/icons/ellipsis-vertical';

	let {
		message,
		expanded = false,
		onToggle,
		onRoot
	}: {
		message: Message;
		expanded?: boolean;
		onToggle?: (id: string) => void;
		// Registers this card's root element with the parent so the thread page can
		// scroll the first-expanded card's header near the top after load. Called
		// with null on unmount. See +page.svelte.
		onRoot?: (el: HTMLElement | null) => void;
	} = $props();

	// Local ref to this card's root; also handed up via onRoot for the page's
	// scroll positioning, and used for scroll-on-expand below.
	let rootEl = $state<HTMLElement | null>(null);
	$effect(() => {
		onRoot?.(rootEl);
		return () => onRoot?.(null);
	});

	// Local optimistic flag state (server truth arrives via next poll).
	let flagged = $state(message.tags.includes('flagged'));
	$effect(() => {
		// Keep in sync if the message prop's tags change under us.
		flagged = message.tags.includes('flagged');
	});

	let detailsOpen = $state(false);

	const fromParsed = $derived(parseAddress(message.from));
	// Android WebView has no popup-window implementation, so target=_blank is a
	// no-op there. A normal navigation reaches Capacitor's WebViewClient, which
	// opens the URL with the appropriate Android app/browser.
	const externalLinkTarget = isNativeAndroid ? undefined : '_blank';

	// ---- add-to-contacts ----
	// `savedState` mirrors the module cache for this sender: undefined = unknown
	// (button hidden), true = already saved (hidden), false = show the button.
	let savedState = $state<boolean | undefined>(undefined);
	let addOpen = $state(false);
	let addName = $state('');
	let addEmail = $state('');
	let saving = $state(false);

	// On expand, probe (once) whether the sender is already a saved contact.
	$effect(() => {
		if (!expanded) return;
		const email = fromParsed.email.toLowerCase();
		if (!email) {
			savedState = undefined;
			return;
		}
		const cached = savedCache.get(email);
		if (cached !== undefined) {
			savedState = cached;
			return;
		}
		let cancelled = false;
		void (async () => {
			try {
				if (!(await isContactsAvailable())) {
					if (!cancelled) savedState = undefined;
					return;
				}
				const saved = await api.isContactSaved(email);
				savedCache.set(email, saved);
				if (!cancelled) savedState = saved;
			} catch {
				// Leave unknown on failure — just don't show the button.
				if (!cancelled) savedState = undefined;
			}
		})();
		return () => {
			cancelled = true;
		};
	});

	function openAddDialog() {
		addName = fromParsed.name && fromParsed.name !== fromParsed.email ? fromParsed.name : '';
		addEmail = fromParsed.email;
		addOpen = true;
	}

	async function saveContact() {
		if (saving) return;
		const email = addEmail.trim();
		if (!email) return;
		saving = true;
		try {
			await api.addContact({ name: addName.trim(), email });
			savedCache.set(email.toLowerCase(), true);
			// Also mark the original sender key so the button hides immediately.
			savedCache.set(fromParsed.email.toLowerCase(), true);
			savedState = true;
			addOpen = false;
		} catch (err) {
			if (err instanceof ApiError && err.status === 503) {
				toast.error('Contacts access needed', {
					description: 'Grant Contacts access on the mail server to save contacts.'
				});
			} else {
				toast.error(err instanceof ApiError ? err.detail : 'Could not add contact');
			}
		} finally {
			saving = false;
		}
	}
	const toList = $derived(parseAddressList(message.to));
	const ccList = $derived(parseAddressList(message.cc));

	// Which account(s) delivered this message — a message can carry more than one
	// account tag. Shown as muted "via <account address>" text in the expanded
	// header only (mockup: the account's own address, e.g. "via owner@example.org").
	// When several accounts carry it, join their addresses.
	const viaLabel = $derived(
		accounts.list
			.filter((a) => message.tags.includes(a.tag))
			.map((a) => a.address ?? a.label)
			.join(' · ')
	);

	// Warm-gray avatar for ALL senders (mockup replaces the hashed palette): a
	// single neutral fill so avatars read as quiet monograms, not a color code.
	const initials = $derived(computeInitials(fromParsed.name, fromParsed.email));
	function computeInitials(name: string, emailAddr: string): string {
		const src = (name || emailAddr || '?').trim();
		const parts = src.split(/\s+/).filter(Boolean);
		if (parts.length >= 2) return (parts[0][0] + parts[1][0]).toUpperCase();
		return (src[0] || '?').toUpperCase();
	}

	// First 100 chars of plaintext (or stripped html) for the collapsed preview.
	const preview = $derived(makePreview(message));
	function makePreview(m: Message): string {
		let text = m.body_text ?? '';
		if (!text && m.body_html) {
			text = m.body_html.replace(/<[^>]+>/g, ' ');
		}
		text = text.replace(/\s+/g, ' ').trim();
		return text.length > 100 ? text.slice(0, 100) + '…' : text;
	}

	const hasAttachments = $derived(message.attachments.length > 0);

	// ---- plaintext rendering: split into lines; each line into text/url
	// segments; quote lines (`> `) get a muted left-border style. Rendering the
	// segments as Svelte text (not {@html}) keeps untrusted plaintext safe.
	const URL_RE = /(https?:\/\/[^\s<>()]+[^\s<>().,!?;:'"])/gi;
	interface Seg {
		text: string;
		href: string | null;
	}
	interface Line {
		quote: number; // quote depth (count of leading '>')
		segs: Seg[];
	}
	function toLines(text: string): Line[] {
		return text.split('\n').map((raw) => {
			let quote = 0;
			let rest = raw;
			const m = rest.match(/^(\s*(?:>\s?)+)/);
			if (m) {
				quote = (m[1].match(/>/g) || []).length;
				rest = rest.slice(m[1].length);
			}
			const segs: Seg[] = [];
			let last = 0;
			rest.replace(URL_RE, (url, _g, idx: number) => {
				if (idx > last) segs.push({ text: rest.slice(last, idx), href: null });
				segs.push({ text: url, href: url });
				last = idx + url.length;
				return url;
			});
			if (last < rest.length) segs.push({ text: rest.slice(last), href: null });
			if (segs.length === 0) segs.push({ text: '', href: null });
			return { quote, segs };
		});
	}
	// Top-posting fold: split the plaintext into fresh `main` + a trailing quoted
	// tail (or null when there's nothing to fold / the sender interleaved). When a
	// fold exists we render only the main lines by default plus a "···" toggle;
	// the quoted lines appear (with the usual quote styling) once opened.
	const split = $derived(message.body_text ? splitTrailingQuote(message.body_text) : null);
	const mainLines = $derived(toLines(split ? split.main : (message.body_text ?? '')));
	const quotedLines = $derived(split ? toLines(split.quoted) : []);
	let quotedOpen = $state(false);
	$effect(() => {
		// Re-fold whenever the message body changes under us.
		message.body_text;
		quotedOpen = false;
	});

	// ---- per-message star toggle ----
	async function toggleFlag(e: MouseEvent) {
		e.stopPropagation();
		const next = !flagged;
		flagged = next; // optimistic
		try {
			await api.tag([message.id], next ? { add: ['flagged'] } : { remove: ['flagged'] });
		} catch (err) {
			flagged = !next; // rollback
			toast.error(err instanceof ApiError ? err.detail : 'Failed to update flag');
		}
	}

	// ---- reply actions (navigate to compose) ----
	function goReply() {
		goto(`/compose?reply=${encodeURIComponent(message.id)}`);
	}
	function goReplyAll() {
		goto(`/compose?reply=${encodeURIComponent(message.id)}&all=1`);
	}
	function goForward() {
		goto(`/compose?forward=${encodeURIComponent(message.id)}`);
	}
	function goEditDraft() {
		goto(`/compose?draft=${encodeURIComponent(message.id)}`);
	}

	// A draft message: the reply/forward cluster doesn't apply — resuming the
	// draft in the composer does. Shown on every viewport (unlike the desktop-only
	// reply row) since a draft has no mobile reply-bar equivalent.
	const isDraft = $derived(message.tags.includes('draft'));

	function handleToggle() {
		const wasExpanded = expanded;
		onToggle?.(message.id);
		// On EXPAND (not collapse), bring this card's header near the top of the
		// scroll container so a tall newly-opened body starts at the top of the
		// screen instead of leaving the reader mid-nowhere. scroll-margin-top on
		// the root (below) accounts for the sticky mobile topbar.
		if (!wasExpanded) {
			void tick().then(() => {
				rootEl?.scrollIntoView({ block: 'start', behavior: 'smooth' });
			});
		}
	}
</script>

<!-- scroll-mt clears the sticky mobile topbar (52px) when this card is scrolled
     to the top of the <main> container; md drops it to a small gap. -->
<div
	bind:this={rootEl}
	data-message-id={message.id}
	class="group/msg scroll-mt-[60px] md:scroll-mt-2"
>
	<!--
	  Header row. The avatar and the right-side cluster (via / attachments / star /
	  date / chevron) are SIBLINGS — never nested inside an interactive element.
	  Collapsed: the sender+preview region is a single toggle <button>. Expanded:
	  the region is a plain div so the inline "Details" control is a valid
	  interactive element (a button can't contain another button).
	-->
	<div class="flex w-full items-center gap-3 px-4 py-3 transition-colors hover:bg-accent/40">
		<Avatar.Root class="size-[34px] shrink-0">
			<Avatar.Fallback
				class="bg-[oklch(0.9_0.006_60)] text-xs font-semibold text-[#57534e] dark:bg-stone-700 dark:text-stone-200"
			>
				{initials}
			</Avatar.Fallback>
		</Avatar.Root>

		{#if expanded}
			<div class="flex min-w-0 flex-1 flex-col gap-0.5">
				<div class="flex min-w-0 items-baseline gap-2">
					<span class="truncate text-sm font-semibold" title={fromParsed.email}>
						{fromParsed.name || fromParsed.email}
					</span>
					{#if fromParsed.email && fromParsed.name !== fromParsed.email}
						<span class="hidden truncate text-xs text-muted-foreground sm:inline">
							{fromParsed.email}
						</span>
					{/if}
					{#if savedState === false && fromParsed.email}
						<button
							type="button"
							onclick={openAddDialog}
							aria-label="Add to Contacts"
							title="Add to Contacts"
							class="inline-flex shrink-0 items-center rounded p-0.5 text-muted-foreground transition-colors hover:bg-accent hover:text-foreground"
						>
							<UserRoundPlus class="size-3.5" />
						</button>
					{/if}
					<!-- List-Unsubscribe, when present: quiet muted text beside the
					     sender, never a filled button or a menu entry. -->
					<UnsubscribeButton {message} sender={fromParsed.name || fromParsed.email} />
				</div>
				<!-- to-line with inline Details disclosure -->
				{#if toList.length || ccList.length}
					<div class="flex min-w-0 items-center gap-1.5 text-xs text-muted-foreground">
						{#if toList.length}
							<span class="truncate">
								to {toList.map((a) => a.name || a.email).join(', ')}
							</span>
						{/if}
						<button
							type="button"
							class="inline-flex shrink-0 items-center p-px hover:text-foreground"
							aria-label={detailsOpen ? 'Hide details' : 'Show details'}
							aria-expanded={detailsOpen}
							onclick={() => (detailsOpen = !detailsOpen)}
						>
							<ChevronDown
								class={cn('size-3.5 transition-transform', detailsOpen && 'rotate-180')}
							/>
						</button>
					</div>
				{/if}
			</div>
		{:else}
			<!-- Collapsed: sender + one-line preview, baseline-aligned with the date. -->
			<button
				type="button"
				onclick={handleToggle}
				class="flex min-w-0 flex-1 cursor-pointer items-baseline gap-2 text-left text-[13px]"
				aria-expanded={expanded}
			>
				<span class="shrink-0 truncate font-semibold" title={fromParsed.email}>
					{fromParsed.name || fromParsed.email}
				</span>
				<span class="min-w-0 flex-1 truncate text-muted-foreground">{preview}</span>
			</button>
		{/if}

		<div class="flex shrink-0 items-center gap-1.5">
			{#if expanded && viaLabel}
				<span class="hidden whitespace-nowrap text-xs text-muted-foreground md:inline">
					via {viaLabel}
				</span>
			{/if}
			{#if hasAttachments}
				<span
					class="inline-flex items-center gap-0.5 text-xs text-muted-foreground"
					title={`${message.attachments.length} attachment${message.attachments.length > 1 ? 's' : ''}`}
				>
					<Paperclip class="size-3.5" />
					{message.attachments.length}
				</span>
			{/if}
			<button
				type="button"
				onclick={toggleFlag}
				title={flagged ? 'Unflag' : 'Flag'}
				aria-label={flagged ? 'Unflag' : 'Flag'}
				class="rounded p-1 text-muted-foreground transition-colors hover:bg-accent hover:text-foreground"
			>
				<Star class={cn('size-4', flagged && 'fill-amber-400 text-amber-500')} />
			</button>
			<time
				class="whitespace-nowrap text-xs tabular-nums text-muted-foreground"
				title={fullDate(message.timestamp)}
				datetime={new Date(message.timestamp * 1000).toISOString()}
			>
				{expanded ? messageTime(message.timestamp) : listTime(message.timestamp)}
			</time>
			<!-- Per-message actions. Expanded cards only: a collapsed row stays a
			     compact one-liner, and the card you're reading is the one you act on. -->
			{#if expanded}
				<DropdownMenu.Root>
					<DropdownMenu.Trigger>
						{#snippet child({ props })}
							<button
								{...props}
								type="button"
								title="Message actions"
								aria-label="Message actions"
								class="rounded p-1 text-muted-foreground transition-colors hover:bg-accent hover:text-foreground data-[state=open]:bg-accent data-[state=open]:text-foreground"
							>
								<EllipsisVertical class="size-4" />
							</button>
						{/snippet}
					</DropdownMenu.Trigger>
					<DropdownMenu.Content align="end" class="w-48">
						<ExportSubmenu kind="message" id={message.id} title={message.subject ?? undefined} flat />
					</DropdownMenu.Content>
				</DropdownMenu.Root>
			{/if}
			<button
				type="button"
				onclick={handleToggle}
				aria-label={expanded ? 'Collapse message' : 'Expand message'}
				class="rounded p-0.5 text-muted-foreground transition-colors hover:text-foreground"
			>
				<ChevronDown
					class={cn('size-4 transition-transform', expanded && 'rotate-180')}
				/>
			</button>
		</div>
	</div>

	{#if expanded}
		<div class="px-4 pb-4 pt-0">
			<!-- Details panel (toggled from the inline "Details" control on the
			     to-line above). -->
			{#if detailsOpen && (toList.length || ccList.length)}
				<div class="mb-3 flex flex-col gap-1 border-l pl-3 text-xs text-muted-foreground">
					{#if fromParsed.email}
						<div class="flex gap-2">
							<span class="w-10 shrink-0 text-right">From</span>
							<span class="min-w-0 break-words text-foreground/80">
								{fromParsed.name}{fromParsed.name !== fromParsed.email
									? ` <${fromParsed.email}>`
									: ''}
							</span>
						</div>
					{/if}
					{#if toList.length}
						<div class="flex gap-2">
							<span class="w-10 shrink-0 text-right">To</span>
							<span class="min-w-0 break-words text-foreground/80">
								{toList
									.map((a) => (a.name && a.name !== a.email ? `${a.name} <${a.email}>` : a.email))
									.join(', ')}
							</span>
						</div>
					{/if}
					{#if ccList.length}
						<div class="flex gap-2">
							<span class="w-10 shrink-0 text-right">Cc</span>
							<span class="min-w-0 break-words text-foreground/80">
								{ccList
									.map((a) => (a.name && a.name !== a.email ? `${a.name} <${a.email}>` : a.email))
									.join(', ')}
							</span>
						</div>
					{/if}
					{#if message.timestamp || message.date}
						<div class="flex gap-2">
							<span class="w-10 shrink-0 text-right">Date</span>
							<span
								class="min-w-0 break-words text-foreground/80"
								title={message.date ?? undefined}
							>
								{message.timestamp ? fullDate(message.timestamp) : message.date}
							</span>
						</div>
					{/if}
				</div>
			{/if}

			<!-- Body. -->
			{#if message.body_html}
				<EmailFrame html={message.body_html} senderEmail={fromParsed.email} />
			{:else if message.body_text}
				<div
					class="whitespace-pre-wrap break-words font-serif text-[15.5px] leading-[1.66] text-foreground"
				>
					{#each mainLines as line, i (i)}
						{#if line.quote > 0}
							<div class="border-l-2 pl-3 text-muted-foreground" style={`margin-left:${(line.quote - 1) * 0.75}rem`}>
								{#each line.segs as seg, j (j)}
									{#if seg.href}
										<a href={seg.href} target={externalLinkTarget} rel="noopener noreferrer" class="text-primary underline underline-offset-2">{seg.text}</a>
									{:else}{seg.text}{/if}
								{/each}
							</div>
						{:else}
							<div>
								{#each line.segs as seg, j (j)}
									{#if seg.href}
										<a href={seg.href} target={externalLinkTarget} rel="noopener noreferrer" class="text-primary underline underline-offset-2">{seg.text}</a>
									{:else}{seg.text}{/if}
								{/each}
							</div>
						{/if}
					{/each}

					<!-- Top-posted quoted tail: hidden behind a Gmail-style "···" pill. -->
					{#if split}
						<button
							type="button"
							onclick={() => (quotedOpen = !quotedOpen)}
							aria-label={quotedOpen ? 'Hide quoted text' : 'Show quoted text'}
							aria-expanded={quotedOpen}
							class="my-1 rounded bg-muted px-2 py-0.5 font-sans text-xs leading-none text-muted-foreground transition-colors hover:bg-accent"
						>
							···
						</button>
						{#if quotedOpen}
							{#each quotedLines as line, i (i)}
								{#if line.quote > 0}
									<div class="border-l-2 pl-3 text-muted-foreground" style={`margin-left:${(line.quote - 1) * 0.75}rem`}>
										{#each line.segs as seg, j (j)}
											{#if seg.href}
												<a href={seg.href} target={externalLinkTarget} rel="noopener noreferrer" class="text-primary underline underline-offset-2">{seg.text}</a>
											{:else}{seg.text}{/if}
										{/each}
									</div>
								{:else}
									<div class="text-muted-foreground">
										{#each line.segs as seg, j (j)}
											{#if seg.href}
												<a href={seg.href} target={externalLinkTarget} rel="noopener noreferrer" class="text-primary underline underline-offset-2">{seg.text}</a>
											{:else}{seg.text}{/if}
										{/each}
									</div>
								{/if}
							{/each}
						{/if}
					{/if}
				</div>
			{:else}
				<p class="text-sm italic text-muted-foreground">No content</p>
			{/if}

			<!-- Attachments. -->
			{#if hasAttachments}
				<div class="mt-3 flex flex-wrap gap-2">
					{#each message.attachments as att (att.part)}
						<AttachmentChip mid={message.id} attachment={att} />
					{/each}
				</div>
			{/if}

			<!-- Draft: a single "Edit draft" action (resume in the composer). Shown at
			     all viewports since a draft has no mobile reply-bar counterpart. -->
			{#if isDraft}
				<div class="mt-4 flex flex-wrap gap-2">
					<Button
						variant="outline"
						onclick={goEditDraft}
						class="h-8 gap-1.5 rounded-lg px-3 text-[13px] font-medium"
					>
						<Pencil class="size-4" />
						Edit draft
					</Button>
				</div>
			{/if}

			<!-- These actions belong to this exact message. Keeping them inside every
			     expanded card lets mobile users choose an older message as the reply or
			     forward source instead of silently targeting the newest thread item. -->
			<div class={cn('mt-4 flex flex-wrap gap-2', isDraft && 'hidden')}>
				<Button
					variant="outline"
					onclick={goReply}
					class="h-[42px] flex-1 gap-1.5 rounded-[9px] px-3 text-sm font-medium md:h-8 md:flex-none md:rounded-lg md:text-[13px]"
				>
					<Reply class="size-4" />
					Reply
				</Button>
				<Button
					variant="outline"
					onclick={goReplyAll}
					class="h-[42px] flex-1 gap-1.5 rounded-[9px] px-3 text-sm font-medium md:h-8 md:flex-none md:rounded-lg md:text-[13px]"
				>
					<ReplyAll class="size-4" />
					Reply all
				</Button>
				<Button
					variant="outline"
					onclick={goForward}
					class="h-[42px] flex-1 gap-1.5 rounded-[9px] px-3 text-sm font-medium md:h-8 md:flex-none md:rounded-lg md:text-[13px]"
				>
					<Forward class="size-4" />
					Forward
				</Button>
			</div>
		</div>
	{/if}
</div>

<!-- Add-to-Contacts dialog: prefilled + editable sender name/email. -->
<Dialog.Root bind:open={addOpen}>
	<Dialog.Content class="sm:max-w-sm">
		<Dialog.Header>
			<Dialog.Title>Add to Contacts</Dialog.Title>
			<Dialog.Description>Save this sender to your macOS Contacts.</Dialog.Description>
		</Dialog.Header>
		<div class="flex flex-col gap-3">
			<div class="flex flex-col gap-1.5">
				<Label for="add-contact-name">Name</Label>
				<Input id="add-contact-name" bind:value={addName} placeholder="Full name" autocomplete="off" />
			</div>
			<div class="flex flex-col gap-1.5">
				<Label for="add-contact-email">Email</Label>
				<Input
					id="add-contact-email"
					bind:value={addEmail}
					placeholder="name@example.com"
					autocomplete="off"
					type="email"
				/>
			</div>
		</div>
		<Dialog.Footer>
			<Button variant="ghost" onclick={() => (addOpen = false)} disabled={saving}>Cancel</Button>
			<Button onclick={saveContact} disabled={saving || !addEmail.trim()}>
				{#if saving}
					<Loader class="size-4 animate-spin" />
					Saving…
				{:else}
					Save
				{/if}
			</Button>
		</Dialog.Footer>
	</Dialog.Content>
</Dialog.Root>
