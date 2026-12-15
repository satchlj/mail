<script lang="ts">
	import { page } from '$app/state';
	import ComposeForm from '#lib/components/app/ComposeForm.svelte';

	// URL contract (SPEC): /compose?reply=<mid> | forward=<mid> | draft=<mid>,
	// all=1 (reply-all). Plain /compose = blank message. `draft` resumes a saved
	// draft message (prefill + carry its id for replace-on-resave / delete-on-send).
	// Reading these reactively lets the same page instance switch modes if the
	// query changes (e.g. reply → forward).
	const params = $derived(page.url.searchParams);
	const replyId = $derived(params.get('reply'));
	const forwardId = $derived(params.get('forward'));
	const draftId = $derived(params.get('draft'));
	const replyAll = $derived(params.get('all') === '1');
	const initialTo = $derived(params.get('to') ?? '');
	const initialCc = $derived(params.get('cc') ?? '');
	const initialBcc = $derived(params.get('bcc') ?? '');
	const initialSubject = $derived(params.get('subject') ?? '');
	const initialBody = $derived(params.get('body') ?? '');

	const mode = $derived<'new' | 'reply' | 'forward' | 'draft'>(
		draftId ? 'draft' : replyId ? 'reply' : forwardId ? 'forward' : 'new'
	);
	const originalId = $derived(draftId ?? replyId ?? forwardId ?? null);

	// A stable key so ComposeForm remounts (and re-runs prefill) when the target
	// message or mode changes — reply→forward, or reply to a different mid.
	const composeKey = $derived(
		[mode, originalId ?? '', replyAll ? 'all' : '', initialTo, initialCc, initialBcc, initialSubject, initialBody].join(':')
	);
</script>

<svelte:head>
	<title>Compose</title>
</svelte:head>

{#key composeKey}
	<ComposeForm
		{mode}
		{originalId}
		{replyAll}
		{initialTo}
		{initialCc}
		{initialBcc}
		{initialSubject}
		{initialBody}
	/>
{/key}
