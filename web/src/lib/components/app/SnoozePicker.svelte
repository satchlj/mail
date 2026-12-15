<script lang="ts">
	// Snooze time picker: preset times, each with its resolved local time on the
	// right, plus "Pick date & time…" which reveals a native date-time input.
	// The stacked (narrow) layout gets a bottom sheet, wider ones a small dialog
	// — a layout question, so it follows width (see layout.ts). Picking closes
	// the picker and hands the wake-up time (epoch seconds) to `onPick`.
	import { tick, untrack } from 'svelte';
	import { MediaQuery } from 'svelte/reactivity';
	import { STACKED_LAYOUT_QUERY } from '#lib/layout.ts';
	import { interceptAndroidBack } from '#lib/native.ts';
	import { wakeTime } from '#lib/format.ts';
	import { snoozeOptions } from '#lib/snooze.ts';
	import { cn } from '#lib/utils.ts';
	import * as Dialog from '#lib/components/ui/dialog/index.ts';
	import * as Sheet from '#lib/components/ui/sheet/index.ts';
	import { Button } from '#lib/components/ui/button/index.ts';
	import { Input } from '#lib/components/ui/input/index.ts';

	let {
		open = $bindable(false),
		count = 1,
		onPick
	}: {
		open?: boolean;
		/** How many threads are being snoozed (titles a bulk snooze). */
		count?: number;
		onPick: (until: number) => void;
	} = $props();

	const stacked = new MediaQuery(STACKED_LAYOUT_QUERY);

	// Resolved once per opening, so the times shown can't drift while it's up.
	let now = $state(new Date());
	const options = $derived(snoozeOptions(now));
	const title = $derived(count > 1 ? `Snooze ${count} threads` : 'Snooze');

	let custom = $state(false);
	let customValue = $state('');
	let customInput = $state<HTMLInputElement | null>(null);

	/** Epoch seconds → a datetime-local value (local wall time, minutes). */
	function inputValue(epochSeconds: number): string {
		const d = new Date(epochSeconds * 1000);
		const pad = (n: number) => String(n).padStart(2, '0');
		return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}T${pad(d.getHours())}:${pad(d.getMinutes())}`;
	}

	// A datetime-local value without an offset parses as local time.
	const customUntil = $derived(
		customValue ? Math.floor(new Date(customValue).getTime() / 1000) : Number.NaN
	);
	const customValid = $derived(Number.isFinite(customUntil) && customUntil * 1000 > now.getTime());

	$effect(() => {
		if (!open) return;
		untrack(() => {
			now = new Date();
			custom = false;
			// Prefill with "Tomorrow" so the custom row is one adjustment away.
			customValue = inputValue(options.find((o) => o.id === 'tomorrow')?.until ?? 0);
		});
		return interceptAndroidBack(() => (open = false));
	});

	function pick(until: number) {
		open = false;
		onPick(until);
	}

	async function revealCustom() {
		custom = true;
		await tick();
		customInput?.focus();
	}

	function submitCustom(e: SubmitEvent) {
		e.preventDefault();
		// Re-check against the clock now, not when the picker opened.
		if (!Number.isFinite(customUntil) || customUntil * 1000 <= Date.now()) return;
		pick(customUntil);
	}
</script>

{#snippet choices(sheet: boolean)}
	{@const row = cn(
		'flex w-full items-center gap-3 text-left outline-none transition-colors',
		sheet
			? 'h-12 px-4 text-[15px] active:bg-accent'
			: 'h-9 rounded-md px-2.5 text-sm hover:bg-accent focus-visible:bg-accent'
	)}
	<div class={cn('flex flex-col', !sheet && '-mx-2.5')}>
		{#each options as option (option.id)}
			<button type="button" class={row} onclick={() => pick(option.until)}>
				<span class="min-w-0 flex-1 truncate">{option.label}</span>
				<span class="shrink-0 text-muted-foreground tabular-nums">{wakeTime(option.until)}</span>
			</button>
		{/each}
		{#if custom}
			<form
				class={cn('flex items-center gap-2', sheet ? 'px-4 py-2' : 'px-2.5 pt-1')}
				onsubmit={submitCustom}
			>
				<Input
					bind:ref={customInput}
					type="datetime-local"
					bind:value={customValue}
					min={inputValue(now.getTime() / 1000)}
					aria-label="Snooze until"
					class={cn('min-w-0 flex-1', sheet && 'h-10')}
				/>
				<Button type="submit" class={cn(sheet && 'h-10')} disabled={!customValid}>Snooze</Button>
			</form>
		{:else}
			<button type="button" class={row} onclick={revealCustom}>Pick date & time…</button>
		{/if}
	</div>
{/snippet}

{#if stacked.current}
	<Sheet.Root bind:open>
		<Sheet.Content
			side="bottom"
			showCloseButton={false}
			class="gap-0 rounded-t-xl p-0"
			style="padding-bottom: calc(0.5rem + env(safe-area-inset-bottom))"
		>
			<Sheet.Header class="px-4 pt-4 pb-2">
				<Sheet.Title class="text-[15px]">{title}</Sheet.Title>
			</Sheet.Header>
			{@render choices(true)}
		</Sheet.Content>
	</Sheet.Root>
{:else}
	<Dialog.Root bind:open>
		<Dialog.Content class="gap-3 sm:max-w-sm">
			<Dialog.Header>
				<Dialog.Title>{title}</Dialog.Title>
			</Dialog.Header>
			{@render choices(false)}
		</Dialog.Content>
	</Dialog.Root>
{/if}
