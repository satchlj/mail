<script lang="ts" module>
	import type { Component } from 'svelte';

	/**
	 * One thread action, as listed by both the mouse right-click menu and this
	 * touch press-and-hold sheet (ThreadList builds one list for both).
	 */
	export interface RowAction {
		id: string;
		label: string;
		icon: Component;
		/** Keyboard shortcut hint, shown in the right-click menu. */
		shortcut?: string;
		destructive?: boolean;
		run: () => void;
	}
</script>

<script lang="ts">
	// Press-and-hold row actions for touch: a bottom sheet with the same actions,
	// in the same order, as the right-click menu. Big (48px) rows for thumbs;
	// monochrome like the rest of the chrome. Picking an action closes the sheet
	// first, then runs it, so a follow-up dialog (snooze picker, block sender)
	// opens on a settled screen. Escape (bits-ui) and Android back close it.
	import { tick } from 'svelte';
	import type { ThreadSummary } from '#lib/types.ts';
	import { interceptAndroidBack } from '#lib/native.ts';
	import { cn } from '#lib/utils.ts';
	import * as Sheet from '#lib/components/ui/sheet/index.ts';

	let {
		open = $bindable(false),
		thread,
		groups
	}: {
		open?: boolean;
		thread: ThreadSummary | null;
		/** Action groups, separated by dividers. */
		groups: RowAction[][];
	} = $props();

	const authors = $derived((thread?.authors ?? '').replace(/\s*\|\s*/g, ' | '));

	$effect(() => {
		if (!open) return;
		return interceptAndroidBack(() => (open = false));
	});

	async function choose(action: RowAction) {
		open = false;
		await tick();
		action.run();
	}
</script>

<Sheet.Root bind:open>
	<Sheet.Content
		side="bottom"
		showCloseButton={false}
		class="gap-0 rounded-t-xl p-0"
		style="padding-bottom: calc(0.5rem + env(safe-area-inset-bottom))"
		data-thread-actions
	>
		<Sheet.Header class="gap-0.5 border-b px-4 pt-4 pb-3">
			<Sheet.Title class="truncate text-[13px] font-semibold">{authors}</Sheet.Title>
			<Sheet.Description class="truncate text-[13px]">
				{thread?.subject || '(no subject)'}
			</Sheet.Description>
		</Sheet.Header>
		<div class="flex flex-col pt-1">
			{#each groups as group, gi (gi)}
				{#if gi > 0}
					<div class="my-1 h-px bg-border" role="separator"></div>
				{/if}
				{#each group as action (action.id)}
					<button
						type="button"
						onclick={() => void choose(action)}
						class={cn(
							'flex h-12 w-full items-center gap-4 px-4 text-left text-[15px] outline-none transition-colors active:bg-accent focus-visible:bg-accent',
							'[&_svg]:size-5 [&_svg]:shrink-0 [&_svg]:text-muted-foreground',
							action.destructive && 'text-destructive [&_svg]:text-destructive'
						)}
					>
						<action.icon />
						{action.label}
					</button>
				{/each}
			{/each}
		</div>
	</Sheet.Content>
</Sheet.Root>
