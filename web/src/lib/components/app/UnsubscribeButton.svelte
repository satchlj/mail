<script lang="ts">
	// Quiet "Unsubscribe" text in a message header, shown only when the message
	// carries List-Unsubscribe. Muted like the header's other metadata — not a
	// filled button and not tucked into a menu.
	//   - one-click / mailto: a small confirm popover, then the server does it
	//     and the text becomes "Unsubscribed".
	//   - http only: a link to the sender's page, opened outside the app.
	import type { Message } from '#lib/types.ts';
	import { isNativeAndroid } from '#lib/native-auth.svelte.ts';
	import {
		mailtoAddress,
		performUnsubscribe,
		serverSideUnsubscribe,
		unsubscribed
	} from '#lib/stores/unsubscribe.svelte.ts';
	import * as Popover from '#lib/components/ui/popover/index.ts';
	import { Button } from '#lib/components/ui/button/index.ts';
	import Check from '@lucide/svelte/icons/check';
	import ArrowUpRight from '@lucide/svelte/icons/arrow-up-right';
	import Loader from '@lucide/svelte/icons/loader-circle';

	let { message, sender }: { message: Message; sender: string } = $props();

	const u = $derived(message.unsubscribe ?? null);
	const done = $derived(unsubscribed.has(message.id));
	const serverSide = $derived(serverSideUnsubscribe(u));
	// Android WebView has no popup windows; a plain navigation is routed to the
	// system browser by the native link bridge (see native.ts).
	const externalLinkTarget = isNativeAndroid ? undefined : '_blank';

	let open = $state(false);
	let busy = $state(false);

	const explanation = $derived(
		u?.one_click
			? 'Sends the mailing list’s one-click unsubscribe request.'
			: `Sends an unsubscribe email to ${mailtoAddress(u?.mailto ?? null)}.`
	);

	async function confirm() {
		if (busy) return;
		busy = true;
		try {
			if (await performUnsubscribe(message)) open = false;
		} finally {
			busy = false;
		}
	}

	const textClass =
		'inline-flex shrink-0 items-center gap-0.5 text-xs text-muted-foreground underline-offset-2 transition-colors hover:text-foreground hover:underline';
</script>

{#if u}
	{#if done}
		<span class="inline-flex shrink-0 items-center gap-1 text-xs text-muted-foreground">
			<Check class="size-3" />
			Unsubscribed
		</span>
	{:else if serverSide}
		<Popover.Root bind:open>
			<Popover.Trigger>
				{#snippet child({ props })}
					<button {...props} type="button" class={textClass}>Unsubscribe</button>
				{/snippet}
			</Popover.Trigger>
			<Popover.Content align="start" class="w-64 gap-3 p-3">
				<div class="flex flex-col gap-1">
					<p class="text-[13px] font-medium">Unsubscribe from {sender}?</p>
					<p class="text-xs text-muted-foreground">{explanation}</p>
				</div>
				<div class="flex justify-end gap-1.5">
					<Button variant="ghost" size="sm" onclick={() => (open = false)} disabled={busy}>
						Cancel
					</Button>
					<Button size="sm" onclick={confirm} disabled={busy}>
						{#if busy}
							<Loader class="size-3.5 animate-spin" />
						{/if}
						Unsubscribe
					</Button>
				</div>
			</Popover.Content>
		</Popover.Root>
	{:else if u.http}
		<a
			href={u.http}
			target={externalLinkTarget}
			rel="noopener noreferrer"
			class={textClass}
			title="Opens the sender’s unsubscribe page"
		>
			Unsubscribe
			<ArrowUpRight class="size-3" />
		</a>
	{/if}
{/if}
