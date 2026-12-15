<script lang="ts">
	// Block a thread's sender. The user picks how wide the block is (this
	// address / the whole domain / the domain and its subdomains), whether mail
	// they already have from that sender moves to Spam, and whether this
	// conversation is reported as spam. When the message offers unsubscribe, the
	// dialog surfaces "Unsubscribe instead" — a gentler way to stop a list.
	// No warnings about blocking big shared domains: the user decides.
	import { untrack } from 'svelte';
	import type { Message, Thread } from '#lib/types.ts';
	import { api, ApiError } from '#lib/api.ts';
	import { accounts } from '#lib/stores/accounts.svelte.ts';
	import { mail } from '#lib/stores/mail.svelte.ts';
	import {
		openExternal,
		performUnsubscribe,
		serverSideUnsubscribe,
		unsubscribed
	} from '#lib/stores/unsubscribe.svelte.ts';
	import { parseAddress } from '#lib/format.ts';
	import { toast } from '#lib/toast.ts';
	import { cn } from '#lib/utils.ts';
	import * as Dialog from '#lib/components/ui/dialog/index.ts';
	import { Button } from '#lib/components/ui/button/index.ts';
	import { Checkbox } from '#lib/components/ui/checkbox/index.ts';
	import { Label } from '#lib/components/ui/label/index.ts';
	import { Skeleton } from '#lib/components/ui/skeleton/index.ts';
	import ArrowUpRight from '@lucide/svelte/icons/arrow-up-right';
	import Loader from '@lucide/svelte/icons/loader-circle';

	let {
		open = $bindable(false),
		threadId,
		thread = null,
		alreadySpam = false,
		onReportSpam
	}: {
		open?: boolean;
		/** Thread whose sender to block; loaded on open unless `thread` is given. */
		threadId: string | null;
		/** The already-loaded thread (reader view) — saves a refetch. */
		thread?: Thread | null;
		/** The conversation is already spam: hide "Report this conversation". */
		alreadySpam?: boolean;
		/** Report the conversation through the caller's optimistic spam flow. */
		onReportSpam?: () => void;
	} = $props();

	type Scope = 'address' | 'domain' | 'subdomains';

	let loaded = $state<Thread | null>(null);
	let loadError = $state<string | null>(null);
	let scope = $state<Scope>('address');
	let moveExisting = $state(true);
	let reportConversation = $state(true);
	let unsubscribing = $state(false);

	// Reset choices and (re)load the thread each time the dialog opens — only
	// on open, so a background update of the reader's thread (e.g. mark-read)
	// can't wipe choices mid-dialog.
	$effect(() => {
		if (!open) return;
		const given = untrack(() => thread);
		const id = untrack(() => threadId);
		scope = 'address';
		moveExisting = true;
		reportConversation = true;
		loadError = null;
		if (given) {
			loaded = given;
			return;
		}
		loaded = null;
		if (!id) return;
		let cancelled = false;
		api.thread(id).then(
			(t) => {
				if (!cancelled) loaded = t;
			},
			(e) => {
				if (!cancelled) loadError = e instanceof ApiError ? e.detail : 'Could not load the sender';
			}
		);
		return () => {
			cancelled = true;
		};
	});

	/**
	 * Whose sender: the newest message not sent by one of our own accounts
	 * (a thread with our replies is still "from" the other party), else the
	 * newest message.
	 */
	const senderMessage = $derived.by<Message | null>(() => {
		const msgs = loaded?.messages ?? [];
		const own = accounts.ownAddresses;
		for (let i = msgs.length - 1; i >= 0; i--) {
			const email = parseAddress(msgs[i].from).email.toLowerCase();
			if (email && !own.has(email)) return msgs[i];
		}
		return msgs[msgs.length - 1] ?? null;
	});
	const sender = $derived(parseAddress(senderMessage?.from));
	const email = $derived(sender.email.toLowerCase());
	const domain = $derived(email.includes('@') ? email.slice(email.lastIndexOf('@') + 1) : '');

	const options = $derived<{ id: Scope; label: string; patterns: string[] }[]>(
		email && domain
			? [
					{ id: 'address', label: 'This address', patterns: [email] },
					{ id: 'domain', label: `Everyone at ${domain}`, patterns: [`*@${domain}`] },
					{
						id: 'subdomains',
						label: `${domain} and its subdomains`,
						patterns: [`*@${domain}`, `*@*.${domain}`]
					}
				]
			: []
	);
	const chosen = $derived(options.find((o) => o.id === scope) ?? options[0]);

	// Unsubscribe instead: offered when the sender's message supports it and
	// it hasn't been done already this session.
	const unsub = $derived(senderMessage?.unsubscribe ?? null);
	const canUnsubscribe = $derived(
		!!senderMessage && !!unsub && !unsubscribed.has(senderMessage.id)
	);

	async function unsubscribeInstead() {
		const msg = senderMessage;
		if (!msg || !unsub || unsubscribing) return;
		if (!serverSideUnsubscribe(unsub)) {
			if (unsub.http) openExternal(unsub.http);
			open = false;
			return;
		}
		unsubscribing = true;
		try {
			if (await performUnsubscribe(msg)) open = false;
		} finally {
			unsubscribing = false;
		}
	}

	async function block() {
		const choice = chosen;
		if (!choice) return;
		const applyExisting = moveExisting;
		const report = reportConversation && !alreadySpam;
		open = false;
		// The conversation goes through the caller's optimistic spam flow (row
		// leaves now, Undo offered) while the block is saved.
		if (report) onReportSpam?.();
		try {
			const result = await api.block({ patterns: choice.patterns, apply_existing: applyExisting });
			// Other conversations from the sender may have just moved to Spam.
			if (applyExisting && result.moved > 0) void mail.refresh({ silent: true });
		} catch (e) {
			toast.error('Failed to block sender', {
				description: e instanceof ApiError ? e.detail : 'Please try again.'
			});
		}
	}
</script>

<Dialog.Root bind:open>
	<Dialog.Content class="gap-5 sm:max-w-md">
		<Dialog.Header>
			<Dialog.Title>Block sender</Dialog.Title>
			<Dialog.Description>
				{#if sender.email}
					New mail from {sender.name && sender.name !== sender.email
						? `${sender.name} <${sender.email}>`
						: sender.email} will go straight to Spam, without notifying.
				{:else}
					New mail from this sender will go straight to Spam, without notifying.
				{/if}
			</Dialog.Description>
		</Dialog.Header>

		{#if loadError}
			<p class="text-sm text-muted-foreground">{loadError}</p>
		{:else if !loaded}
			<div class="flex flex-col gap-2">
				<Skeleton class="h-9 w-full" />
				<Skeleton class="h-9 w-full" />
				<Skeleton class="h-9 w-full" />
			</div>
		{:else if options.length === 0}
			<p class="text-sm text-muted-foreground">This message has no sender address to block.</p>
		{:else}
			<fieldset class="flex flex-col gap-1">
				<legend class="sr-only">What to block</legend>
				{#each options as option (option.id)}
					<label
						class={cn(
							'flex cursor-pointer items-start gap-2.5 rounded-md px-2.5 py-2 transition-colors hover:bg-accent/60',
							scope === option.id && 'bg-accent'
						)}
					>
						<input
							type="radio"
							name="block-scope"
							value={option.id}
							bind:group={scope}
							class="mt-0.5 size-3.5 shrink-0 accent-primary"
						/>
						<span class="flex min-w-0 flex-col gap-0.5">
							<span class="text-[13px] font-medium">{option.label}</span>
							<span class="truncate font-mono text-xs text-muted-foreground">
								{option.patterns.join(', ')}
							</span>
						</span>
					</label>
				{/each}
			</fieldset>

			<div class="flex flex-col gap-2.5">
				<div class="flex items-center gap-2.5 px-2.5">
					<Checkbox id="block-move-existing" bind:checked={moveExisting} />
					<Label for="block-move-existing" class="text-[13px] font-normal">
						Move existing mail from them to Spam
					</Label>
				</div>
				{#if !alreadySpam}
					<div class="flex items-center gap-2.5 px-2.5">
						<Checkbox id="block-report-conversation" bind:checked={reportConversation} />
						<Label for="block-report-conversation" class="text-[13px] font-normal">
							Report this conversation as spam
						</Label>
					</div>
				{/if}
			</div>

			{#if canUnsubscribe}
				<p class="px-2.5 text-xs text-muted-foreground">
					Just want the emails to stop?
					<button
						type="button"
						onclick={unsubscribeInstead}
						disabled={unsubscribing}
						class="inline-flex items-center gap-0.5 font-medium text-foreground underline-offset-2 hover:underline disabled:opacity-50"
					>
						Unsubscribe instead
						{#if unsubscribing}
							<Loader class="size-3 animate-spin" />
						{:else if !serverSideUnsubscribe(unsub)}
							<ArrowUpRight class="size-3" />
						{/if}
					</button>
				</p>
			{/if}
		{/if}

		<Dialog.Footer>
			<Button variant="ghost" onclick={() => (open = false)}>Cancel</Button>
			<Button onclick={block} disabled={!chosen}>Block</Button>
		</Dialog.Footer>
	</Dialog.Content>
</Dialog.Root>
