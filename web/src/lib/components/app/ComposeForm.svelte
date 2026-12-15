<script lang="ts">
	import { onMount, tick } from 'svelte';
	import { goto, beforeNavigate } from '$app/navigation';
	import { toast } from '#lib/toast.ts';

	import { api, ApiError } from '#lib/api.ts';
	import { accounts } from '#lib/stores/accounts.svelte.ts';
	import { type Message } from '#lib/types.ts';
	import { parseAddress, parseAddressList, fullDate, formatSize } from '#lib/format.ts';
	import {
		collectRecipients as collectRecipientsExcluding,
		joinAddresses,
		quoteText as quote,
		stripPrefix
	} from '#lib/compose-helpers.ts';
	import { replyQuoteText } from '#lib/quote.ts';

	import { Button } from '#lib/components/ui/button/index.ts';
	import { Input } from '#lib/components/ui/input/index.ts';
	import { Label } from '#lib/components/ui/label/index.ts';
	import AddressAutocomplete from './AddressAutocomplete.svelte';
	import { Textarea } from '#lib/components/ui/textarea/index.ts';
	import * as Select from '#lib/components/ui/select/index.ts';
	import * as Dialog from '#lib/components/ui/dialog/index.ts';

	import Paperclip from '@lucide/svelte/icons/paperclip';
	import X from '@lucide/svelte/icons/x';
	import Loader from '@lucide/svelte/icons/loader-circle';
	import Send from '@lucide/svelte/icons/send';
	import Trash2 from '@lucide/svelte/icons/trash-2';
	import FileIcon from '@lucide/svelte/icons/file';
	import Forward from '@lucide/svelte/icons/forward';
	import Save from '@lucide/svelte/icons/save';
	import Quote from '@lucide/svelte/icons/quote';
	import PencilLine from '@lucide/svelte/icons/pencil-line';

	type Mode = 'new' | 'reply' | 'forward' | 'draft';

	let {
		mode = 'new',
		originalId = null,
		replyAll = false,
		initialTo = '',
		initialCc = '',
		initialBcc = '',
		initialSubject = '',
		initialBody = ''
	}: {
		mode?: Mode;
		originalId?: string | null;
		replyAll?: boolean;
		initialTo?: string;
		initialCc?: string;
		initialBcc?: string;
		initialSubject?: string;
		initialBody?: string;
	} = $props();

	const LAST_ACCOUNT_KEY = 'mail.last-account';

	// ---- form state ----
	// The from-account is identified by its account NAME (the server's /api/send
	// `account` field resolves a name OR an address). `accountValue` is bound to
	// the shadcn Select (string-typed); `account` resolves it to the account
	// metadata, falling back to the first configured account.
	let accountValue = $state<string>(defaultAccountName());
	const account = $derived(
		accounts.byName(accountValue) ?? accounts.first
	);
	let to = $state('');
	let cc = $state('');
	let bcc = $state('');
	let subject = $state('');
	let body = $state('');
	// Reply quotes are carried in the outgoing plaintext but kept out of the
	// editable textarea. This prevents inherited quote chains from making the
	// composer enormous and gives the user's new text the whole writing area.
	let replyQuote = $state('');
	let showReplyQuote = $state(false);
	let showCc = $state(false);
	let showBcc = $state(false);

	// in_reply_to (reply only). Set during prefill.
	let inReplyTo = $state<string | null>(null);

	// Message-id of a saved draft this composer is tied to: set when RESUMING a
	// draft (mode 'draft'), and updated whenever we save one. Drives the draft
	// lifecycle — a re-save passes it as `replaces` (supersede the old copy), and
	// a successful send deletes it (best-effort cleanup). null = no draft yet.
	let draftId = $state<string | null>(null);

	// Forward mode: the original is re-sent losslessly by the server (its HTML,
	// inline images, and attachments carried over). We keep only a quiet,
	// non-editable indicator here — its label + attachment count. Not part of
	// the user-editable form, so it stays out of the dirty snapshot.
	let forwardSubject = $state('');
	let forwardAttachmentCount = $state(0);
	let forwardSender = $state('');
	let forwardDate = $state('');

	// ---- attachments ----
	let attachments = $state<File[]>([]);
	let dragActive = $state(false);
	let fileInput: HTMLInputElement | null = $state(null);

	// ---- lifecycle / status ----
	let prefilling = $state(mode !== 'new');
	let prefillError = $state<string | null>(null);
	let sending = $state(false);

	// ---- dirty tracking ----
	// A pristine snapshot is captured after prefill; any divergence => dirty.
	let baseline = $state('');
	// Set true only when the user chooses to discard (bypasses the guard).
	let discarding = $state(false);
	let discardOpen = $state(false);
	let pendingNav: (() => void) | null = null;

	let toField: HTMLInputElement | null = $state(null);
	let mobileBodyField: HTMLTextAreaElement | null = $state(null);
	let desktopBodyField: HTMLTextAreaElement | null = $state(null);

	/** The rendered composer exists in both responsive layouts. Pick the visible
	 * textarea so reply focus and quote editing work on mobile as well as desktop. */
	function visibleBodyField(): HTMLTextAreaElement | null {
		for (const field of [mobileBodyField, desktopBodyField]) {
			if (field && field.offsetParent !== null) return field;
		}
		return mobileBodyField ?? desktopBodyField;
	}

	/**
	 * Preferred default send-from account NAME, in priority order:
	 *   1. the user's configured default-from (settings), when set + still valid —
	 *      an explicit choice wins over the implicit "last used";
	 *   2. the last account used (persisted), if still a valid configured account;
	 *   3. the first configured account.
	 * Empty string until the account list loads (Select shows no value briefly).
	 */
	function defaultAccountName(): string {
		const df = accounts.defaultFrom;
		if (df && accounts.byName(df)) return df;
		if (typeof localStorage !== 'undefined') {
			const saved = localStorage.getItem(LAST_ACCOUNT_KEY);
			if (saved && accounts.byName(saved)) return saved;
		}
		return accounts.first?.name ?? '';
	}

	/** The set of the user's own addresses (all accounts), lowercased. */
	const OWN_ADDRESSES = $derived(accounts.ownAddresses);

	/** Which account a message belongs to, matched by tag (first in order wins). */
	function messageAccountName(msg: Message): string {
		return accounts.forMessage(msg.tags)?.name ?? defaultAccountName();
	}

	function collectRecipients(
		raws: (string | null | undefined)[]
	): { name: string; email: string }[] {
		return collectRecipientsExcluding(raws, OWN_ADDRESSES);
	}

	/**
	 * Resolve a reply target after account metadata has loaded. Incoming mail
	 * goes to Reply-To (when present) or From. If the selected message is one
	 * the user sent, From is an own address, so address the first person it was
	 * sent to. Never everyone: a reply-all'd message lists every recipient in To,
	 * and plain Reply must not quietly turn into Reply all.
	 */
	function replyRecipients(msg: Message): { name: string; email: string }[] {
		const sender = collectRecipients([msg.reply_to || msg.from]);
		if (sender.length) return sender;
		return collectRecipients([msg.to, msg.cc]).slice(0, 1);
	}

	async function prefill() {
		if (mode === 'new' || !originalId) {
			to = initialTo;
			cc = initialCc;
			bcc = initialBcc;
			subject = initialSubject;
			body = initialBody;
			showCc = !!initialCc;
			showBcc = !!initialBcc;
			prefilling = false;
			captureBaseline();
			return;
		}
		prefilling = true;
		prefillError = null;
		try {
			// The layout starts this load too; AccountsStore shares the in-flight
			// promise so reply derivation cannot race own-address/account metadata.
			const [, msg] = await Promise.all([accounts.load(), api.message(originalId)]);
			accountValue = messageAccountName(msg);

			const origSubject = msg.subject ?? '';
			const origBody = msg.body_text ?? '';
			const fromParsed = parseAddress(msg.from);
			const dateLabel = msg.date || (msg.timestamp ? fullDate(msg.timestamp) : '');

			if (mode === 'draft') {
				// Resume a saved draft: restore the editable fields verbatim (no
				// quoting / own-address stripping — this IS the user's own draft), and
				// carry the draft's message-id so a re-save supersedes it and a send
				// deletes it. NOTE: the message API exposes no Bcc or In-Reply-To/
				// References headers, so a draft's Bcc and reply-threading are not
				// restored (see report).
				inReplyTo = null;
				draftId = originalId;
				subject = origSubject;
				to = msg.to ?? '';
				if (msg.cc) {
					cc = msg.cc;
					showCc = true;
				}
				body = origBody;
			} else if (mode === 'reply') {
				inReplyTo = originalId;
				if (replyAll) {
					// Reply-all: Reply-To/from + to + cc, minus every own address.
					to = joinAddresses(collectRecipients([msg.reply_to ?? msg.from, msg.to, msg.cc]));
					// If the sender had cc'd others, surface them in Cc as well?
					// SPEC folds everyone into To for reply-all; keep it simple.
				} else {
					to = joinAddresses(replyRecipients(msg));
				}
				subject = `Re: ${stripPrefix(origSubject, /^\s*re\s*:\s*/i)}`;
				const attribution = `On ${dateLabel}, ${fromParsed.name || fromParsed.email} wrote:`;
				// Quote the selected message's fresh content, not the quote chain it
				// inherited from earlier messages in the thread.
				replyQuote = `${attribution}\n${quote(replyQuoteText(origBody))}`;
				body = '';
			} else {
				// Forward. The server re-sends the ORIGINAL message losslessly
				// (its HTML, inline images, attachments) with the user's note on
				// top — so the textarea holds ONLY the note, never the original
				// body. A quiet indicator (below) shows what's being forwarded.
				inReplyTo = null;
				to = '';
				subject = `Fwd: ${stripPrefix(origSubject, /^\s*fwd?\s*:\s*/i)}`;
				forwardSubject = origSubject;
				forwardAttachmentCount = msg.attachments?.length ?? 0;
				forwardSender = fromParsed.name || fromParsed.email;
				forwardDate = msg.timestamp ? fullDate(msg.timestamp) : (msg.date ?? '');
				body = '';
			}
		} catch (e) {
			prefillError = e instanceof ApiError ? e.detail : 'Could not load the original message.';
		} finally {
			prefilling = false;
			captureBaseline();
			await tick();
			focusInitial();
		}
	}

	/** Snapshot the current field state; used to detect user edits. */
	function captureBaseline() {
		baseline = snapshot();
	}

	function snapshot(): string {
		return JSON.stringify({
			account: accountValue,
			to,
			cc,
			bcc,
			subject,
			body,
			attachments: attachments.length
		});
	}

	const isDirty = $derived(snapshot() !== baseline);

	function focusInitial() {
		if (mode === 'reply') {
			const field = visibleBodyField();
			field?.focus();
			field?.setSelectionRange(0, 0);
		} else if (mode === 'draft') {
			// Resume writing at the end of the restored body.
			const field = visibleBodyField();
			field?.focus();
			const end = body.length;
			field?.setSelectionRange(end, end);
		} else {
			toField?.focus();
		}
	}

	onMount(() => {
		void accounts.load();
		void prefill();
	});

	// ---- attachments handling ----
	function addFiles(files: FileList | File[] | null) {
		if (!files) return;
		const incoming = Array.from(files);
		if (!incoming.length) return;
		// De-dupe by name+size+lastModified so re-selecting the same file no-ops.
		const key = (f: File) => `${f.name} ${f.size} ${f.lastModified}`;
		const existing = new Set(attachments.map(key));
		const merged = [...attachments];
		for (const f of incoming) {
			if (!existing.has(key(f))) {
				existing.add(key(f));
				merged.push(f);
			}
		}
		attachments = merged;
	}

	function removeAttachment(index: number) {
		attachments = attachments.filter((_, i) => i !== index);
	}

	function onFileChange(e: Event) {
		const input = e.currentTarget as HTMLInputElement;
		addFiles(input.files);
		// Reset so selecting the same file again re-fires change.
		input.value = '';
	}

	function onDragOver(e: DragEvent) {
		e.preventDefault();
		if (e.dataTransfer) e.dataTransfer.dropEffect = 'copy';
		dragActive = true;
	}

	function onDragLeave(e: DragEvent) {
		// Only clear when leaving the card, not its children.
		if (e.currentTarget === e.target) dragActive = false;
	}

	function onDrop(e: DragEvent) {
		e.preventDefault();
		dragActive = false;
		if (e.dataTransfer?.files?.length) addFiles(e.dataTransfer.files);
	}

	// ---- validation (loose: each token must contain an @) ----
	/** True when every comma-token in `raw` parses to an address with an @. */
	function validTokens(raw: string): boolean {
		if (!raw.trim()) return true; // empty cc/bcc is fine
		const parsed = parseAddressList(raw);
		return parsed.length > 0 && parsed.every((a) => /.+@.+/.test(a.email));
	}

	/** Bare recipient emails for the send API. Both current backends split
	 * request fields on commas, so stripping display names also prevents a comma
	 * inside a correctly quoted name from becoming an accidental recipient. */
	function recipientEmails(raw: string): string {
		return parseAddressList(raw)
			.map((a) => a.email.trim())
			.filter(Boolean)
			.join(', ');
	}

	function firstError(): string | null {
		if (!account?.name || !account.address) return 'Choose a From account before sending.';
		if (!to.trim()) return 'Add at least one recipient.';
		if (!validTokens(to)) return 'Some "To" addresses look invalid.';
		if (showCc && cc.trim() && !validTokens(cc)) return 'Some "Cc" addresses look invalid.';
		if (showBcc && bcc.trim() && !validTokens(bcc)) return 'Some "Bcc" addresses look invalid.';
		return null;
	}

	/** Body as transmitted/saved. The compact reply quote remains out of the
	 * textarea but is still part of the standards-compatible plaintext email. */
	function outgoingBody(): string {
		if (mode !== 'reply' || !replyQuote) return body;
		if (!body) return `\n\n${replyQuote}`;
		const separator = body.endsWith('\n\n') ? '' : body.endsWith('\n') ? '\n' : '\n\n';
		return `${body}${separator}${replyQuote}`;
	}

	/** Move the compact quote into the textarea for interleaved replies. Once
	 * moved, replyQuote is cleared so outgoingBody() cannot append it twice. */
	async function editQuotedMessage() {
		if (!replyQuote) return;
		body = body ? outgoingBody() : replyQuote;
		replyQuote = '';
		showReplyQuote = false;
		await tick();
		const field = visibleBodyField();
		field?.focus();
		const end = body.length;
		field?.setSelectionRange(end, end);
	}

	// ---- send ----
	function runBackgroundSend(
		formData: FormData,
		usedAccount: { name: string } | null,
		staleDraft: string | null
	) {
		const toastId = toast.loading('Sending message…');

		void api.send(formData).then(
			() => {
				if (typeof localStorage !== 'undefined' && usedAccount) {
					localStorage.setItem(LAST_ACCOUNT_KEY, usedAccount.name);
				}
				// This message came from a saved draft — remove it now it's sent.
				if (staleDraft) {
					api.deleteDraft(staleDraft).catch((err) => {
						console.warn('draft cleanup after send failed', err);
					});
				}
				toast.dismiss(toastId);
			},
			(e) => {
				const detail = e instanceof ApiError ? e.detail : 'Failed to send message.';
				toast.error('Message not sent', {
					id: toastId,
					description: detail,
					duration: 12_000,
					action: {
						label: 'Retry',
						onClick: () => runBackgroundSend(formData, usedAccount, staleDraft)
					}
				});
			}
		);
	}

	function send() {
		if (sending) return;
		const err = firstError();
		if (err) {
			toast.error(err);
			return;
		}
		sending = true;
		const fd = new FormData();
		// Send the account name; the server resolves name-or-address. Fall back to
		// the raw select value if the list hasn't resolved (shouldn't happen).
		fd.set('account', account?.name ?? accountValue);
		fd.set('to', recipientEmails(to));
		fd.set('cc', showCc ? recipientEmails(cc) : '');
		fd.set('bcc', showBcc ? recipientEmails(bcc) : '');
		fd.set('subject', subject);
		fd.set('body', outgoingBody());
		if (mode === 'reply' && inReplyTo) fd.set('in_reply_to', inReplyTo);
		if (mode === 'forward' && originalId) fd.set('forward_of', originalId);
		for (const f of attachments) fd.append('attachments', f, f.name);

		// Hand the request to a closure that survives this composer unmounting,
		// then return to the inbox immediately. Its global toast is updated on
		// completion and offers a retry if delivery fails.
		const usedAccount = account ? { name: account.name } : null;
		const staleDraft = draftId;
		draftId = null;
		runBackgroundSend(fd, usedAccount, staleDraft);

		discarding = true;
		attachments = [];
		baseline = snapshot();
		void goto('/').catch(() => {
			// Navigation failure should not permit a duplicate click while the
			// already-queued request is still in flight.
			toast.error('Message is sending, but the inbox could not be opened.');
		});
	}

	// ---- save draft ----
	let savingDraft = $state(false);

	/**
	 * Persist the current fields as a draft. Returns true on success. Updates
	 * `draftId` to the new copy's message-id and passes the previous one as
	 * `replaces` so re-saving supersedes it instead of piling up duplicates.
	 * NOTE: attachments are NOT part of the draft payload — they aren't saved
	 * (see report); the composer keeps them in memory for an actual send.
	 */
	async function saveDraft(): Promise<boolean> {
		if (!account?.name || !account.address) {
			toast.error('Choose a From account before saving a draft.');
			return false;
		}
		try {
			const res = await api.saveDraft({
				account: account?.name ?? accountValue,
				to: to.trim() || undefined,
				cc: showCc ? cc.trim() || undefined : undefined,
				bcc: showBcc ? bcc.trim() || undefined : undefined,
				subject: subject || undefined,
				body: outgoingBody() || undefined,
				in_reply_to: mode === 'reply' && inReplyTo ? inReplyTo : undefined,
				replaces: draftId ?? undefined
			});
			draftId = res.id;
			return true;
		} catch (e) {
			toast.error('Draft not saved', {
				description: e instanceof ApiError ? e.detail : 'Please try again.'
			});
			return false;
		}
	}

	/**
	 * Save draft then run the pending navigation (the three-way exit dialog's
	 * primary action). On failure the toast fires and we stay put — the dialog
	 * remains open so the user can retry, discard, or keep editing.
	 */
	async function saveDraftAndLeave() {
		if (savingDraft) return;
		savingDraft = true;
		const ok = await saveDraft();
		savingDraft = false;
		if (!ok) return;
		discardOpen = false;
		const nav = pendingNav;
		pendingNav = null;
		discarding = true;
		// Wait a tick so `discarding` is applied before navigation triggers guard.
		queueMicrotask(() => nav?.());
	}

	/**
	 * Explicit "Save draft" action-bar affordance: save and close without going
	 * through the Escape/guard flow. On failure the toast fires and we stay.
	 */
	async function saveDraftAndClose() {
		if (savingDraft || sending) return;
		savingDraft = true;
		const ok = await saveDraft();
		savingDraft = false;
		if (!ok) return;
		// Clear the dirty guard, then leave.
		discarding = true;
		baseline = snapshot();
		await goto('/');
	}

	// ---- discard / navigation guard ----
	function attemptLeave() {
		if (!isDirty) {
			discarding = true;
			if (history.length > 1) history.back();
			else void goto('/');
			return;
		}
		pendingNav = () => {
			if (history.length > 1) history.back();
			else void goto('/');
		};
		discardOpen = true;
	}

	function confirmDiscard() {
		discardOpen = false;
		discarding = true;
		const nav = pendingNav;
		pendingNav = null;
		// Wait a tick so `discarding` is applied before navigation triggers guard.
		queueMicrotask(() => nav?.());
	}

	function cancelDiscard() {
		discardOpen = false;
		pendingNav = null;
	}

	// Intercept back/forward and link navigations while dirty.
	beforeNavigate((nav) => {
		if (discarding || !isDirty) return;
		nav.cancel();
		pendingNav = () => {
			discarding = true;
			if (nav.to) void goto(nav.to.url);
			else if (history.length > 1) history.back();
			else void goto('/');
		};
		discardOpen = true;
	});

	// Warn on hard browser unload (refresh / tab close) when dirty.
	function onBeforeUnload(e: BeforeUnloadEvent) {
		if (isDirty && !discarding) {
			e.preventDefault();
			e.returnValue = '';
		}
	}

	// ---- keyboard: Cmd/Ctrl+Enter send, Esc discard ----
	function onKeydown(e: KeyboardEvent) {
		if ((e.metaKey || e.ctrlKey) && e.key === 'Enter') {
			e.preventDefault();
			void send();
			return;
		}
		if (e.key === 'Escape') {
			// If a Select/dialog is open, let it handle Escape itself.
			const target = e.target as HTMLElement | null;
			if (target?.closest('[role="dialog"],[role="listbox"]')) return;

			// First Escape dismisses focus, second one attempts to leave. When a
			// field inside the compose card is focused, keyboard.ts's global Escape
			// already blurs it on this same press — so we must NOT also attemptLeave
			// (otherwise a pristine compose both blurs AND navigates away). We test
			// e.target (the event's original target, unaffected by the blur that
			// already ran) rather than document.activeElement. Blur here too (idempotent)
			// and stop; the next Escape, with nothing focused, falls through to leave.
			const isField =
				target &&
				(target.tagName === 'INPUT' || target.tagName === 'TEXTAREA') &&
				target.closest('[aria-label="Compose message"]');
			if (isField) {
				e.preventDefault();
				target.blur();
				return;
			}

			e.preventDefault();
			attemptLeave();
		}
	}

	const accountAddress = $derived(account?.address ?? '');

	// When composing a NEW message, adopt the default send-from once the runtime
	// list resolves (the initial $state ran before /api/config + /api/settings
	// returned). Reply/forward/draft set the account explicitly during prefill, so
	// only fill a blank — and only apply the settings default-from to a NEW
	// message (a reply that failed to resolve its account still falls back to the
	// first account, never the default-from).
	$effect(() => {
		if (accountValue || !accounts.first) return;
		accountValue = mode === 'new' ? defaultAccountName() : accounts.first.name;
	});
</script>

{#snippet accountLoadStatus()}
	{#if accounts.error}
		<div role="status" class="border-b px-4 py-2 text-sm text-destructive">
			{accounts.error}
			<button type="button" class="ml-2 underline" onclick={() => void accounts.load()}>
				Retry loading accounts
			</button>
		</div>
	{:else if accounts.loaded && !accounts.list.length}
		<div role="status" class="border-b px-4 py-2 text-sm text-destructive">No sending accounts are configured.</div>
	{/if}
{/snippet}

<svelte:window onbeforeunload={onBeforeUnload} onkeydown={onKeydown} />

<!-- ============ MOBILE compose (below md): full-screen ============ -->
<!-- Per Mobile v1 prototype: 52px topbar (X · title · paperclip · trash),
     bordered field rows, flex-1 serif body, bottom bar with a single Send. The
     column fills the main scroll area so the body textarea grows to fit. -->
<div
	role="form"
	aria-label="Compose message"
	class="flex min-h-full flex-col md:hidden"
	ondragover={onDragOver}
	ondragleave={onDragLeave}
	ondrop={onDrop}
>
	<!-- Topbar -->
	<div class="flex h-[52px] shrink-0 items-center gap-2.5 border-b px-3">
		<Button
			variant="ghost"
			size="icon-sm"
			onclick={attemptLeave}
			disabled={sending}
			aria-label="Close"
			title="Discard"
		>
			<X class="size-5" />
		</Button>
		<span class="flex-1 text-base font-semibold">
			{mode === 'draft' ? 'Edit draft' : mode === 'reply' ? 'Reply' : mode === 'forward' ? 'Forward' : 'New message'}
		</span>
		<Button
			variant="ghost"
			size="icon-sm"
			onclick={() => fileInput?.click()}
			aria-label="Attach files"
			title="Attach"
		>
			<Paperclip class="size-[19px]" />
		</Button>
		<Button
			variant="ghost"
			size="icon-sm"
			class="text-muted-foreground"
			onclick={attemptLeave}
			disabled={sending}
			aria-label="Discard"
			title="Discard"
		>
			<Trash2 class="size-[19px]" />
		</Button>
	</div>

	{#if prefillError}
		<div class="border-b px-4 py-3 text-sm text-destructive">{prefillError}</div>
	{/if}

	<!-- Fields -->
	{@render accountLoadStatus()}
	<div class="flex flex-1 flex-col">
		<!-- From -->
		<div class="flex items-center gap-2.5 border-b px-4">
			<span class="w-[52px] shrink-0 text-[13px] text-muted-foreground">From</span>
			<Select.Root type="single" bind:value={accountValue}>
				<Select.Trigger
					aria-label="From account"
					class="h-11 flex-1 border-0 px-0 text-sm shadow-none focus-visible:ring-0 dark:bg-transparent dark:hover:bg-transparent"
					disabled={prefilling}
				>
					<span class="truncate">{accountAddress || (accounts.loading ? 'Loading accounts…' : 'Choose a From account')}</span>
				</Select.Trigger>
				<Select.Content>
					{#each accounts.list as acct (acct.name)}
						<Select.Item value={acct.name} label={acct.address ?? acct.name}>
							<span class="flex flex-col">
								<span>{acct.address ?? acct.name}</span>
								<span class="text-xs text-muted-foreground">{acct.label}</span>
							</span>
						</Select.Item>
					{/each}
				</Select.Content>
			</Select.Root>
		</div>

		<!-- To (with Cc/Bcc toggles trailing) -->
		<div class="flex items-center gap-2.5 border-b px-4">
			<span class="w-[52px] shrink-0 text-[13px] text-muted-foreground">To</span>
			<AddressAutocomplete
				bind:value={to}
				placeholder="name@example.com"
				aria-label="To"
				class="h-11 flex-1 border-0 px-0 text-sm shadow-none focus-visible:ring-0"
			/>
			<div class="flex shrink-0 gap-1 text-xs">
				{#if !showCc}
					<button
						type="button"
						class="rounded px-1.5 py-1 text-muted-foreground"
						onclick={() => (showCc = true)}>Cc</button
					>
				{/if}
				{#if !showBcc}
					<button
						type="button"
						class="rounded px-1.5 py-1 text-muted-foreground"
						onclick={() => (showBcc = true)}>Bcc</button
					>
				{/if}
			</div>
		</div>

		{#if showCc}
			<div class="flex items-center gap-2.5 border-b px-4">
				<span class="w-[52px] shrink-0 text-[13px] text-muted-foreground">Cc</span>
				<AddressAutocomplete
					bind:value={cc}
					placeholder="name@example.com"
					aria-label="Cc"
					class="h-11 flex-1 border-0 px-0 text-sm shadow-none focus-visible:ring-0"
				/>
			</div>
		{/if}
		{#if showBcc}
			<div class="flex items-center gap-2.5 border-b px-4">
				<span class="w-[52px] shrink-0 text-[13px] text-muted-foreground">Bcc</span>
				<AddressAutocomplete
					bind:value={bcc}
					placeholder="name@example.com"
					aria-label="Bcc"
					class="h-11 flex-1 border-0 px-0 text-sm shadow-none focus-visible:ring-0"
				/>
			</div>
		{/if}

		<!-- Subject -->
		<div class="flex items-center gap-2.5 border-b px-4">
			<span class="w-[52px] shrink-0 text-[13px] text-muted-foreground">Subject</span>
			<Input
				bind:value={subject}
				placeholder="Subject"
				autocomplete="off"
				aria-label="Subject"
				class="h-11 flex-1 border-0 px-0 text-sm shadow-none focus-visible:ring-0 dark:bg-transparent"
			/>
		</div>

		<!-- Body: flex-1 serif -->
		<Textarea
			bind:ref={mobileBodyField}
			bind:value={body}
			placeholder="Write your message…"
			aria-label="Message body"
			class="min-h-40 flex-1 resize-none rounded-none border-0 px-4 py-4 font-serif text-[15.5px] leading-[1.6] shadow-none [field-sizing:fixed] focus-visible:ring-0 dark:bg-transparent"
			disabled={prefilling}
		/>

		<!-- The quote is included when sending, but collapsed away from the
		     writing surface. Its capped preview can never push Send off-screen. -->
		{#if mode === 'reply' && replyQuote}
			<div class="border-t px-4 py-2.5 text-xs text-muted-foreground">
				<div class="flex flex-wrap items-center gap-1">
					<button
						type="button"
						class="flex items-center gap-2 rounded-md px-1 py-1 hover:bg-muted hover:text-foreground"
						onclick={() => (showReplyQuote = !showReplyQuote)}
						aria-expanded={showReplyQuote}
					>
						<Quote class="size-3.5" />
						{showReplyQuote ? 'Hide quoted message' : 'Show quoted message'}
					</button>
					<button
						type="button"
						class="flex items-center gap-2 rounded-md px-2 py-1 hover:bg-muted hover:text-foreground"
						onclick={editQuotedMessage}
					>
						<PencilLine class="size-3.5" />
						Edit quoted message
					</button>
				</div>
				{#if showReplyQuote}
					<pre class="mt-2 max-h-40 overflow-auto whitespace-pre-wrap rounded-md bg-muted/40 p-3 font-serif text-xs leading-relaxed text-foreground">{replyQuote}</pre>
				{/if}
			</div>
		{/if}

		<!-- Attachment chips -->
		{#if attachments.length}
			<div class="flex flex-wrap gap-2 border-t px-4 py-3">
				{#each attachments as file, i (file.name + file.size + file.lastModified)}
					<div class="flex max-w-full items-center gap-2 rounded-md border bg-muted/40 px-2 py-1 text-xs">
						<FileIcon class="size-3.5 shrink-0 text-muted-foreground" />
						<span class="truncate" title={file.name}>{file.name}</span>
						<span class="shrink-0 text-muted-foreground">{formatSize(file.size)}</span>
						<button
							type="button"
							class="shrink-0 rounded p-0.5 text-muted-foreground"
							aria-label={`Remove ${file.name}`}
							onclick={() => removeAttachment(i)}
						>
							<X class="size-3.5" />
						</button>
					</div>
				{/each}
			</div>
		{/if}

		<!-- Forward indicator (quiet, non-editable): identifies the exact selected
		     message that rides along losslessly. Mirrors the desktop indicator and
		     is excluded from the dirty snapshot (always-present, not user content). -->
		{#if mode === 'forward' && !prefilling && !prefillError}
			<div
				data-forward-source
				class="flex items-start gap-2 border-t px-4 py-2.5 text-xs text-muted-foreground"
			>
				<Forward class="mt-0.5 size-3.5 shrink-0" />
				<span class="min-w-0">
					Forwarding only this message{forwardSender ? ` from ${forwardSender}` : ''}{forwardDate
						? ` (${forwardDate})`
						: ''}:
					<span class="text-foreground">{forwardSubject || '(no subject)'}</span>.{forwardAttachmentCount > 0
						? ` Its ${forwardAttachmentCount} attachment${forwardAttachmentCount === 1 ? '' : 's'} will be included.`
						: ''} Later replies in the thread are not included.
				</span>
			</div>
		{/if}
	</div>

	<!-- Bottom action bar: single left-aligned 46px Send. -->
	<div
		class="flex shrink-0 items-center gap-2 border-t px-4 pt-3"
		style="padding-bottom: calc(0.75rem + env(safe-area-inset-bottom))"
	>
		<Button
			variant="default"
			class="h-[46px] gap-2 rounded-xl px-6 text-[15px]"
			onclick={send}
			disabled={sending || prefilling}
			title="Send (⌘↵)"
		>
			{#if sending}
				<Loader class="size-4 animate-spin" />
				Sending…
			{:else}
				<Send class="size-[17px]" />
				Send
			{/if}
		</Button>
		<Button
			variant="outline"
			class="h-[46px] gap-2 rounded-xl px-5 text-[15px]"
			onclick={saveDraftAndClose}
			disabled={savingDraft || sending || prefilling}
			title="Save as draft"
		>
			{#if savingDraft}
				<Loader class="size-4 animate-spin" />
				Saving…
			{:else}
				<Save class="size-[17px]" />
				Draft
			{/if}
		</Button>
	</div>
</div>

<!-- ============ DESKTOP compose (md and up): centered card — UNCHANGED ============ -->
<div class="mx-auto hidden w-full max-w-2xl p-0 md:mt-16 md:block md:p-4">
	<!-- The card doubles as the drop zone. Full-bleed on mobile (no border /
	     radius), a bordered card from md up. -->
	<div
		role="form"
		aria-label="Compose message"
		class="relative rounded-none border-0 bg-card text-card-foreground shadow-sm transition-shadow md:rounded-xl md:border {dragActive
			? 'ring-2 ring-primary ring-offset-2 ring-offset-background'
			: ''}"
		ondragover={onDragOver}
		ondragleave={onDragLeave}
		ondrop={onDrop}
	>
		{#if dragActive}
			<div
				class="pointer-events-none absolute inset-0 z-10 flex items-center justify-center rounded-none bg-primary/5 text-sm font-medium text-primary md:rounded-xl"
			>
				<Paperclip class="mr-2 size-4" /> Drop files to attach
			</div>
		{/if}

		{#if prefillError}
			<div class="border-b px-4 py-3 text-sm text-destructive">
				{prefillError}
			</div>
		{/if}

		{@render accountLoadStatus()}
		<div class="flex flex-col gap-3 p-4">
			<!-- From (account) -->
			<div class="flex items-center">
				<Label class="w-[60px] shrink-0 pr-3 text-right text-[13px] text-muted-foreground" for="compose-from">From</Label>
				<Select.Root type="single" bind:value={accountValue}>
					<Select.Trigger id="compose-from" class="w-full" disabled={prefilling}>
						<span class="truncate">{accountAddress || (accounts.loading ? 'Loading accounts…' : 'Choose a From account')}</span>
					</Select.Trigger>
					<Select.Content>
						{#each accounts.list as acct (acct.name)}
							<Select.Item value={acct.name} label={acct.address ?? acct.name}>
								<span class="flex flex-col">
									<span>{acct.address ?? acct.name}</span>
									<span class="text-xs text-muted-foreground">{acct.label}</span>
								</span>
							</Select.Item>
						{/each}
					</Select.Content>
				</Select.Root>
			</div>

			<!-- To -->
			<div class="flex items-center">
				<Label class="w-[60px] shrink-0 pr-3 text-right text-[13px] text-muted-foreground" for="compose-to">To</Label>
				<div class="flex flex-1 items-center gap-2">
					<AddressAutocomplete
						id="compose-to"
						bind:ref={toField}
						bind:value={to}
						placeholder="name@example.com, …"
						aria-label="To"
						class="flex-1"
					/>
					<div class="flex shrink-0 gap-1 text-xs">
						{#if !showCc}
							<button
								type="button"
								class="rounded px-1.5 py-0.5 text-muted-foreground hover:bg-muted hover:text-foreground"
								onclick={() => (showCc = true)}>Cc</button
							>
						{/if}
						{#if !showBcc}
							<button
								type="button"
								class="rounded px-1.5 py-0.5 text-muted-foreground hover:bg-muted hover:text-foreground"
								onclick={() => (showBcc = true)}>Bcc</button
							>
						{/if}
					</div>
				</div>
			</div>

			<!-- Cc -->
			{#if showCc}
				<div class="flex items-center">
					<Label class="w-[60px] shrink-0 pr-3 text-right text-[13px] text-muted-foreground" for="compose-cc">Cc</Label>
					<AddressAutocomplete
						id="compose-cc"
						bind:value={cc}
						placeholder="name@example.com, …"
						aria-label="Cc"
						class="flex-1"
					/>
				</div>
			{/if}

			<!-- Bcc -->
			{#if showBcc}
				<div class="flex items-center">
					<Label class="w-[60px] shrink-0 pr-3 text-right text-[13px] text-muted-foreground" for="compose-bcc">Bcc</Label>
					<AddressAutocomplete
						id="compose-bcc"
						bind:value={bcc}
						placeholder="name@example.com, …"
						aria-label="Bcc"
						class="flex-1"
					/>
				</div>
			{/if}

			<!-- Subject -->
			<div class="flex items-center">
				<Label class="w-[60px] shrink-0 pr-3 text-right text-[13px] text-muted-foreground" for="compose-subject">Subject</Label>
				<Input
					id="compose-subject"
					bind:value={subject}
					placeholder="Subject"
					autocomplete="off"
					class="flex-1"
				/>
			</div>

			<!-- Body -->
			<Textarea
				bind:ref={desktopBodyField}
				bind:value={body}
				placeholder="Write your message…"
				aria-label="Message body"
				class="min-h-64 max-h-[40vh] resize-y overflow-y-auto font-serif text-[15px] leading-[1.6]"
				disabled={prefilling}
			/>

			{#if mode === 'reply' && replyQuote}
				<div class="text-xs text-muted-foreground">
					<div class="flex flex-wrap items-center gap-1">
						<button
							type="button"
							class="flex items-center gap-2 rounded-md px-2 py-1.5 hover:bg-muted hover:text-foreground"
							onclick={() => (showReplyQuote = !showReplyQuote)}
							aria-expanded={showReplyQuote}
						>
							<Quote class="size-3.5" />
							{showReplyQuote ? 'Hide quoted message' : 'Show quoted message'}
						</button>
						<button
							type="button"
							class="flex items-center gap-2 rounded-md px-2 py-1.5 hover:bg-muted hover:text-foreground"
							onclick={editQuotedMessage}
						>
							<PencilLine class="size-3.5" />
							Edit quoted message
						</button>
					</div>
					{#if showReplyQuote}
						<pre class="mt-1 max-h-48 overflow-auto whitespace-pre-wrap rounded-md border bg-muted/30 p-3 font-serif text-xs leading-relaxed text-foreground">{replyQuote}</pre>
					{/if}
				</div>
			{/if}

			<!-- Attachment chips -->
			{#if attachments.length}
				<div class="flex flex-wrap gap-2">
					{#each attachments as file, i (file.name + file.size + file.lastModified)}
						<div
							class="flex max-w-full items-center gap-2 rounded-md border bg-muted/40 px-2 py-1 text-xs"
						>
							<FileIcon class="size-3.5 shrink-0 text-muted-foreground" />
							<span class="truncate" title={file.name}>{file.name}</span>
							<span class="shrink-0 text-muted-foreground">{formatSize(file.size)}</span>
							<button
								type="button"
								class="shrink-0 rounded p-0.5 text-muted-foreground hover:bg-muted hover:text-foreground"
								aria-label={`Remove ${file.name}`}
								onclick={() => removeAttachment(i)}
							>
								<X class="size-3.5" />
							</button>
						</div>
					{/each}
				</div>
			{/if}

			<!-- Forward indicator (quiet, non-editable). Present whenever forwarding;
			     identifies the exact selected message that rides along losslessly. Not
			     user content, so it's excluded from the dirty snapshot. Shared by
			     desktop card and mobile full-screen layouts. -->
			{#if mode === 'forward' && !prefilling && !prefillError}
				<div
					data-forward-source
					class="flex items-start gap-2 rounded-md border bg-muted/30 px-3 py-2 text-xs text-muted-foreground"
				>
					<Forward class="mt-0.5 size-3.5 shrink-0" />
					<span class="min-w-0">
						Forwarding only this message{forwardSender ? ` from ${forwardSender}` : ''}{forwardDate
							? ` (${forwardDate})`
							: ''}:
						<span class="text-foreground">{forwardSubject || '(no subject)'}</span>.{forwardAttachmentCount > 0
							? ` Its ${forwardAttachmentCount} attachment${forwardAttachmentCount === 1 ? '' : 's'} will be included.`
							: ''} Later replies in the thread are not included.
					</span>
				</div>
			{/if}
		</div>

		<!-- Action bar. Send (icon-left) on the left; attach + discard cluster on
		     the right. The ⌘↵ shortcut is kept (see onKeydown) but its visible hint
		     is folded into the Send button's tooltip title. -->
		<div class="sticky bottom-0 z-10 flex items-center justify-between gap-2 border-t bg-card px-4 py-3">
			<div class="flex items-center gap-2">
				<Button
					variant="default"
					onclick={send}
					disabled={sending || prefilling}
					title="Send (⌘↵)"
				>
					{#if sending}
						<Loader class="size-4 animate-spin" />
						Sending…
					{:else}
						<Send class="size-4" />
						Send
					{/if}
				</Button>
				<!-- Save draft + close, without going through the Escape/exit flow. -->
				<Button
					variant="outline"
					onclick={saveDraftAndClose}
					disabled={savingDraft || sending || prefilling}
					title="Save as draft"
				>
					{#if savingDraft}
						<Loader class="size-4 animate-spin" />
						Saving…
					{:else}
						<Save class="size-4" />
						Save draft
					{/if}
				</Button>
			</div>
			<div class="flex items-center gap-0.5">
				<Button
					variant="ghost"
					size="icon"
					onclick={() => fileInput?.click()}
					aria-label="Attach files"
					title="Attach"
				>
					<Paperclip class="size-4" />
				</Button>
				<Button
					variant="ghost"
					size="icon"
					class="text-muted-foreground"
					onclick={attemptLeave}
					disabled={sending}
					aria-label="Discard"
					title="Discard"
				>
					<Trash2 class="size-4" />
				</Button>
			</div>
		</div>

		<!-- Hidden multiple file input -->
		<input
			bind:this={fileInput}
			type="file"
			multiple
			class="hidden"
			onchange={onFileChange}
			aria-hidden="true"
			tabindex="-1"
		/>
	</div>
</div>

<!-- Exit dialog: three-way — save the draft (primary), discard it, or keep
     editing. Save persists via POST /api/draft then navigates away. -->
<Dialog.Root bind:open={discardOpen}>
	<Dialog.Content class="sm:max-w-sm">
		<Dialog.Header>
			<Dialog.Title>Save this draft?</Dialog.Title>
			<Dialog.Description>
				You have unsaved changes. Save them as a draft, or discard them.
			</Dialog.Description>
		</Dialog.Header>
		<Dialog.Footer>
			<Button variant="ghost" onclick={cancelDiscard} disabled={savingDraft}>Keep editing</Button>
			<Button variant="ghost" class="text-destructive hover:text-destructive" onclick={confirmDiscard} disabled={savingDraft}>
				Discard
			</Button>
			<Button onclick={saveDraftAndLeave} disabled={savingDraft}>
				{#if savingDraft}
					<Loader class="size-4 animate-spin" />
					Saving…
				{:else}
					Save draft
				{/if}
			</Button>
		</Dialog.Footer>
	</Dialog.Content>
</Dialog.Root>
