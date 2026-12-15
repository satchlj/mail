<script lang="ts">
	import { toggleMode, mode } from 'mode-watcher';
	import { Button } from '#lib/components/ui/button/index.ts';
	import * as Tooltip from '#lib/components/ui/tooltip/index.ts';
	import Sun from '@lucide/svelte/icons/sun';
	import Moon from '@lucide/svelte/icons/moon';

	let { class: className = '', tooltip = true }: { class?: string; tooltip?: boolean } =
		$props();

	const isDark = $derived(mode.current === 'dark');
</script>

{#snippet toggleButton(props: Record<string, unknown>)}
	<Button
		{...props}
		variant="ghost"
		size="icon-sm"
		class={className}
		onclick={toggleMode}
		aria-label="Toggle theme"
	>
		{#if isDark}
			<Moon class="size-4" />
		{:else}
			<Sun class="size-4" />
		{/if}
	</Button>
{/snippet}

{#if tooltip}
	<Tooltip.Root>
		<Tooltip.Trigger>
			{#snippet child({ props })}
				{@render toggleButton(props)}
			{/snippet}
		</Tooltip.Trigger>
		<Tooltip.Content side="bottom">
			{isDark ? 'Dark' : 'Light'} mode
		</Tooltip.Content>
	</Tooltip.Root>
{:else}
	{@render toggleButton({})}
{/if}
