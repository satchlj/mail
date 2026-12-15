<script lang="ts">
	// A single downloadable attachment. Renders as an anchor to the raw part
	// bytes (server sends Content-Disposition: attachment) with a type-derived
	// icon, filename, and human size.
	import type { Attachment } from '#lib/types.ts';
	import { api } from '#lib/api.ts';
	import { formatSize } from '#lib/format.ts';
	import { cn } from '#lib/utils.ts';
	import Paperclip from '@lucide/svelte/icons/paperclip';
	import FileText from '@lucide/svelte/icons/file-text';
	import FileImage from '@lucide/svelte/icons/file-image';
	import FileArchive from '@lucide/svelte/icons/file-archive';
	import FileAudio from '@lucide/svelte/icons/file-audio';
	import FileVideo from '@lucide/svelte/icons/file-video';
	import FileSpreadsheet from '@lucide/svelte/icons/file-spreadsheet';
	import Download from '@lucide/svelte/icons/download';

	let {
		mid,
		attachment,
		class: className
	}: { mid: string; attachment: Attachment; class?: string } = $props();

	const url = $derived(api.partUrl(mid, attachment.part));

	function iconFor(ctype: string, filename: string) {
		const t = (ctype || '').toLowerCase();
		const name = (filename || '').toLowerCase();
		if (t.startsWith('image/')) return FileImage;
		if (t.startsWith('audio/')) return FileAudio;
		if (t.startsWith('video/')) return FileVideo;
		if (t === 'application/pdf' || name.endsWith('.pdf')) return FileText;
		if (
			t.includes('spreadsheet') ||
			t === 'text/csv' ||
			/\.(csv|xlsx?|ods)$/.test(name)
		)
			return FileSpreadsheet;
		if (
			t.includes('zip') ||
			t.includes('tar') ||
			t.includes('compressed') ||
			/\.(zip|tar|gz|tgz|rar|7z|bz2)$/.test(name)
		)
			return FileArchive;
		if (t.startsWith('text/') || /\.(txt|md|log)$/.test(name)) return FileText;
		return Paperclip;
	}

	const Icon = $derived(iconFor(attachment.content_type, attachment.filename));
	const sizeLabel = $derived(formatSize(attachment.size));
</script>

<a
	href={url}
	download={attachment.filename}
	title={`${attachment.filename}${sizeLabel ? ` · ${sizeLabel}` : ''}`}
	class={cn(
		'group/att inline-flex max-w-full items-center gap-2 rounded-md border bg-card px-2.5 py-1.5 text-xs transition-colors hover:bg-accent hover:text-accent-foreground',
		className
	)}
>
	<Icon class="size-4 shrink-0 text-muted-foreground" />
	<span class="min-w-0 truncate font-medium">{attachment.filename}</span>
	{#if sizeLabel}
		<span class="shrink-0 text-muted-foreground tabular-nums">{sizeLabel}</span>
	{/if}
	<Download
		class="size-3.5 shrink-0 text-muted-foreground opacity-0 transition-opacity group-hover/att:opacity-100"
	/>
</a>
