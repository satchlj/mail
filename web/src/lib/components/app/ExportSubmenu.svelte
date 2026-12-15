<script lang="ts">
	// "Export ›" submenu for a DropdownMenu: the whole thread (mbox original) or
	// one message (eml original). Shared by the thread page's overflow menus and
	// each message card's menu.
	import * as DropdownMenu from '#lib/components/ui/dropdown-menu/index.ts';
	import { exportMail, exportOptions, exportState, type ExportKind } from '#lib/export.svelte.ts';
	import { isNativeAndroid } from '#lib/native-auth.svelte.ts';
	import type { ExportFormat } from '#lib/api.ts';
	import type { Component } from 'svelte';
	import { MediaQuery } from 'svelte/reactivity';
	import Share from '@lucide/svelte/icons/share';
	import Download from '@lucide/svelte/icons/download';
	import FileText from '@lucide/svelte/icons/file-text';
	import FileType from '@lucide/svelte/icons/file-type';
	import FileCode from '@lucide/svelte/icons/file-code';
	import Mail from '@lucide/svelte/icons/mail';

	let {
		kind,
		id,
		title,
		flat = false
	}: {
		kind: ExportKind;
		id: string;
		/** Subject, used as the share sheet title. */
		title?: string;
		/** List the formats directly under an "Export as" label instead of a submenu
		 *  (for menus where export is the only thing on offer). */
		flat?: boolean;
	} = $props();

	const ICONS: Record<ExportFormat, Component> = {
		pdf: FileText,
		md: FileType,
		html: FileCode,
		mbox: Mail,
		eml: Mail
	};

	// Touch devices get the file through a share sheet; desktop downloads it.
	const shares =
		isNativeAndroid ||
		(typeof matchMedia === 'function' && matchMedia('(pointer: coarse)').matches);
	const TriggerIcon = shares ? Share : Download;
	const options = $derived(exportOptions(kind));
	// A phone has no room beside the menu: a side-cascade can overflow the
	// screen edge (collision handling only slides it vertically), so drop the
	// submenu below its trigger, where it slides horizontally to fit.
	const narrow = new MediaQuery('max-width: 767px');
</script>

{#snippet items()}
	{#each options as option (option.format)}
		{@const Icon = ICONS[option.format]}
		<DropdownMenu.Item
			disabled={exportState.busy}
			onSelect={() => void exportMail(kind, id, option.format, title)}
		>
			<Icon class="size-4" />
			{option.label}
		</DropdownMenu.Item>
	{/each}
{/snippet}

{#if flat}
	<DropdownMenu.Group data-export-menu={kind}>
		<DropdownMenu.Label class="flex items-center gap-2 text-xs font-normal text-muted-foreground">
			<TriggerIcon class="size-3.5" />
			Export as
		</DropdownMenu.Label>
		{@render items()}
	</DropdownMenu.Group>
{:else}
<DropdownMenu.Sub>
	<DropdownMenu.SubTrigger class={narrow.current ? '[&>svg:last-child]:rotate-90' : undefined}>
		<TriggerIcon class="size-4" />
		Export
	</DropdownMenu.SubTrigger>
	<!-- Portaled so the parent menu's scroll container can't clip it. -->
	<DropdownMenu.Portal>
		<DropdownMenu.SubContent
			class="z-50 w-44"
			side={narrow.current ? 'bottom' : 'right'}
			align={narrow.current ? 'end' : 'start'}
			sideOffset={narrow.current ? 2 : 0}
			collisionPadding={8}
			data-export-menu={kind}
		>
			{@render items()}
		</DropdownMenu.SubContent>
	</DropdownMenu.Portal>
</DropdownMenu.Sub>
{/if}
