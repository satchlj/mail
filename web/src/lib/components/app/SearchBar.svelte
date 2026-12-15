<script lang="ts">
	// Search omnibar. The topbar footprint is a fake-input button (desktop) and
	// an icon button (mobile); both open a shadcn Command Dialog bound to
	// `ui.searchOpen` (the keyboard agent flips it via `/` and Cmd/Ctrl+K).
	//
	// The dialog runs its own async search against RAW notmuch syntax, so cmdk's
	// built-in fuzzy filter is disabled (`shouldFilter={false}`) — we render
	// exactly the items we choose. cmdk auto-highlights the first item, so the
	// default Enter target is a "search all" sentinel (→ full results in the
	// list); arrowing onto a thread row and pressing Enter opens that thread.

	import { tick } from 'svelte';
	import { goto } from '$app/navigation';
	import { api, ApiError, type ContactSuggestion } from '#lib/api.ts';
	import { mail } from '#lib/stores/mail.svelte.ts';
	import { ui } from '#lib/stores/ui.svelte.ts';
	import { searchStore } from '#lib/stores/search.svelte.ts';
	import { accounts } from '#lib/stores/accounts.svelte.ts';
	import { listTime, parseAddress } from '#lib/format.ts';
	import { cn } from '#lib/utils.ts';
	import type { ThreadSummary } from '#lib/types.ts';

	import * as Command from '#lib/components/ui/command/index.ts';
	import * as Dialog from '#lib/components/ui/dialog/index.ts';
	import * as Select from '#lib/components/ui/select/index.ts';
	import { Button } from '#lib/components/ui/button/index.ts';
	import { Input } from '#lib/components/ui/input/index.ts';
	import AddressAutocomplete from './AddressAutocomplete.svelte';

	import Search from '@lucide/svelte/icons/search';
	import SlidersHorizontal from '@lucide/svelte/icons/sliders-horizontal';
	import ArrowLeft from '@lucide/svelte/icons/arrow-left';
	import Check from '@lucide/svelte/icons/check';
	import CornerDownLeft from '@lucide/svelte/icons/corner-down-left';
	import LoaderCircle from '@lucide/svelte/icons/loader-circle';
	import TriangleAlert from '@lucide/svelte/icons/triangle-alert';
	import Clock from '@lucide/svelte/icons/clock';
	import Bookmark from '@lucide/svelte/icons/bookmark';
	import BookmarkPlus from '@lucide/svelte/icons/bookmark-plus';
	import X from '@lucide/svelte/icons/x';
	import UserRound from '@lucide/svelte/icons/user-round';
	import History from '@lucide/svelte/icons/history';

	const SEARCH_LIMIT = 8;
	const DEBOUNCE_MS = 250;

	// ---- omnibar state ----
	let query = $state('');
	let selectedValue = $state('');
	let inputEl = $state<HTMLInputElement | null>(null);

	let results = $state<ThreadSummary[]>([]);
	let searching = $state(false);
	let searchError = $state<string | null>(null);

	// A monotonic token guards against a slow in-flight search clobbering a newer
	// one (type fast → the last query wins regardless of network ordering).
	let searchToken = 0;
	let debounceTimer: ReturnType<typeof setTimeout> | null = null;

	// ---- save-current-search sub-dialog ----
	let saveOpen = $state(false);
	let saveName = $state('');
	let saveNameEl = $state<HTMLInputElement | null>(null);

	const trimmedQuery = $derived(query.trim());
	const hasQuery = $derived(trimmedQuery.length > 0);

	// ---- from:/to: address completion (query mode) ----
	// When the input ends with `from:<partial>` or `to:<partial>`, surface a
	// "Contacts" group whose rows complete the token with `<field>:<email> `.
	const ADDR_TOKEN_RE = /(from|to):([^\s"]*)$/;
	const addrMatch = $derived(query.match(ADDR_TOKEN_RE));
	let addrSuggestions = $state<ContactSuggestion[]>([]);
	let addrToken = 0;
	let addrTimer: ReturnType<typeof setTimeout> | null = null;

	$effect(() => {
		// Track the trailing address token; debounce a suggest for its partial.
		const m = addrMatch;
		if (addrTimer) {
			clearTimeout(addrTimer);
			addrTimer = null;
		}
		if (!ui.searchOpen || ui.searchMode !== 'query' || !m) {
			addrSuggestions = [];
			return;
		}
		const partial = m[2];
		const mine = ++addrToken;
		addrTimer = setTimeout(() => {
			void (async () => {
				try {
					const res = await api.suggestContacts(partial, 8);
					if (mine !== addrToken) return;
					addrSuggestions = [...res.contacts, ...res.history];
				} catch {
					if (mine !== addrToken) return;
					addrSuggestions = [];
				}
			})();
		}, 200);
	});

	/** Complete the trailing from:/to: token with the chosen email, keep dialog open. */
	async function completeAddress(email: string) {
		const m = query.match(ADDR_TOKEN_RE);
		if (!m) return;
		const field = m[1];
		const before = query.slice(0, m.index ?? 0);
		query = `${before}${field}:${email} `;
		addrSuggestions = [];
		addrToken++;
		await tick();
		inputEl?.focus();
		const end = query.length;
		inputEl?.setSelectionRange(end, end);
	}

	// ---- filter builder (second dialog face; ui.searchMode === 'builder') ----
	// Account options map to the notmuch account tags, built from the runtime
	// account list. `value` is the account tag (or 'all'); `tag` is the compiled
	// `tag:<tag>` fragment. Labels use short_label to match the sidebar chips.
	const ACCOUNT_OPTIONS = $derived<{ value: string; label: string; tag: string | null }[]>([
		{ value: 'all', label: 'All accounts', tag: null },
		...accounts.list.map((a) => ({
			value: a.tag,
			label: a.short_label,
			tag: `tag:${a.tag}`
		}))
	]);

	let bAccount = $state('all');
	let bFrom = $state('');
	let bSubject = $state('');
	let bUnread = $state(false);
	let bFlagged = $state(false);
	let bAttachment = $state(false);

	const bAccountLabel = $derived(
		ACCOUNT_OPTIONS.find((o) => o.value === bAccount)?.label ?? 'All accounts'
	);

	function resetBuilder() {
		bAccount = 'all';
		bFrom = '';
		bSubject = '';
		bUnread = false;
		bFlagged = false;
		bAttachment = false;
	}

	/** Double-quote a notmuch term value only when it contains whitespace. */
	function quoteTerm(v: string): string {
		return /\s/.test(v) ? `"${v}"` : v;
	}

	/** Compile the builder fields into an AND-joined notmuch query string. */
	function compileBuilderQuery(): string {
		const parts: string[] = [];
		const accountTag = ACCOUNT_OPTIONS.find((o) => o.value === bAccount)?.tag;
		if (accountTag) parts.push(accountTag);
		const from = bFrom.trim();
		if (from) parts.push(`from:${quoteTerm(from)}`);
		const subject = bSubject.trim();
		if (subject) parts.push(`subject:${quoteTerm(subject)}`);
		if (bUnread) parts.push('tag:unread');
		if (bFlagged) parts.push('tag:flagged');
		if (bAttachment) parts.push('tag:attachment');
		return parts.join(' ');
	}

	const builderQuery = $derived.by(() => {
		// Re-read every field so the derived tracks them (compileBuilderQuery reads
		// them but the .by callback needs the dependency graph via these reads).
		void [bAccount, bFrom, bSubject, bUnread, bFlagged, bAttachment];
		return compileBuilderQuery();
	});

	function runBuilderSearch() {
		const q = builderQuery.trim();
		if (!q) return;
		runFullSearch(q);
	}

	// Syntax token chips. `insert` is placed at the caret; `label` is what shows
	// on the chip (e.g. `is:unread` displays but inserts the notmuch `tag:unread`).
	const SYNTAX_TOKENS: { insert: string; label: string; hint: string }[] = [
		{ insert: 'from:', label: 'from:', hint: 'sender' },
		{ insert: 'to:', label: 'to:', hint: 'recipient' },
		{ insert: 'subject:', label: 'subject:', hint: 'subject text' },
		{ insert: 'tag:', label: 'tag:', hint: 'label' },
		{ insert: 'date:2026-06..', label: 'date:2026-06..', hint: 'month range' },
		{ insert: 'date:7d..', label: 'date:7d..', hint: 'last 7 days' },
		{ insert: 'attachment:pdf', label: 'attachment:pdf', hint: 'has a PDF' },
		{ insert: 'tag:unread', label: 'is:unread', hint: 'unread only' }
	];

	// Open/close side effects: reset transient state and focus the input.
	$effect(() => {
		if (ui.searchOpen) {
			// Fresh open: keep query empty so Syntax/Recent/Saved show first.
			searchError = null;
			// Focus the omnibar only in query mode (builder has its own fields).
			if (ui.searchMode === 'query') void focusInput();
		} else {
			// Closed: cancel any pending search and clear ephemeral bits so the
			// next open is a fresh omnibar (no stale query, results, or cursor).
			cancelDebounce();
			searching = false;
			results = [];
			searchError = null;
			query = '';
			selectedValue = '';
			saveOpen = false;
			saveName = '';
			resetBuilder();
			// Always reopen in the raw-query face; the header's sliders icon flips
			// this back to 'builder' when it wants the field builder.
			ui.searchMode = 'query';
		}
	});

	/** Switch the open dialog between the omnibar and the filter builder. */
	function setMode(mode: 'query' | 'builder') {
		ui.searchMode = mode;
		if (mode === 'query') void focusInput();
	}

	async function focusInput() {
		await tick();
		inputEl?.focus();
	}

	function cancelDebounce() {
		if (debounceTimer) {
			clearTimeout(debounceTimer);
			debounceTimer = null;
		}
	}

	// Debounced live search. Runs whenever `query` changes while the dialog is
	// open. Empty query → no request; just show the empty-state groups.
	$effect(() => {
		const q = trimmedQuery;
		cancelDebounce();
		if (!ui.searchOpen) return;
		if (!q) {
			searching = false;
			searchError = null;
			results = [];
			return;
		}
		searching = true;
		searchError = null;
		debounceTimer = setTimeout(() => void runSearch(q), DEBOUNCE_MS);
	});

	async function runSearch(q: string) {
		const token = ++searchToken;
		searching = true;
		try {
			const rows = await api.search(q, { limit: SEARCH_LIMIT });
			if (token !== searchToken) return; // superseded by a newer keystroke
			results = rows;
			searchError = null;
		} catch (e) {
			if (token !== searchToken) return;
			results = [];
			// notmuch parse errors come back as 400s — surface as syntax feedback.
			searchError = e instanceof ApiError ? 'Invalid query' : 'Search failed';
		} finally {
			if (token === searchToken) searching = false;
		}
	}

	// ---- actions ----

	function close() {
		ui.searchOpen = false;
	}

	/** Run the full query in the list view and close the dialog. */
	function runFullSearch(q: string = trimmedQuery) {
		const value = q.trim();
		if (!value) return;
		searchStore.addRecent(value);
		// mail.setView already navigates to `/?q=…` (its goto targets the list
		// route). A separate goto('/') would strip the query, so we don't add one.
		mail.setView({ q: value });
		close();
	}

	/** Open a single thread from a result row. */
	function openThread(thread: ThreadSummary) {
		// Record the query that surfaced this thread so it lands in Recent.
		if (trimmedQuery) searchStore.addRecent(trimmedQuery);
		goto(`/thread/${encodeURIComponent(thread.thread)}`, {
			state: { threadMessageCount: thread.total ?? thread.matched ?? 1 }
		});
		close();
	}

	/** Insert a syntax token at the caret, keeping the dialog open + focused. */
	async function insertToken(token: string) {
		const el = inputEl;
		if (!el) {
			// Fallback: append with a separating space.
			query = query ? `${query.replace(/\s*$/, '')} ${token}` : token;
		} else {
			const start = el.selectionStart ?? query.length;
			const end = el.selectionEnd ?? query.length;
			const before = query.slice(0, start);
			const after = query.slice(end);
			// Add a leading space when butting up against a non-space char.
			const needsSpace = before.length > 0 && !/\s$/.test(before);
			const prefix = needsSpace ? ' ' : '';
			const insert = prefix + token;
			query = before + insert + after;
			const caret = start + insert.length;
			await tick();
			el.focus();
			el.setSelectionRange(caret, caret);
		}
	}

	// ---- save current search ----

	function openSaveDialog() {
		saveName = '';
		saveOpen = true;
		void (async () => {
			await tick();
			saveNameEl?.focus();
		})();
	}

	function confirmSave() {
		const name = saveName.trim();
		if (!name || !trimmedQuery) return;
		searchStore.save(name, trimmedQuery);
		saveOpen = false;
		saveName = '';
		void focusInput();
	}

	function onSaveKeydown(e: KeyboardEvent) {
		if (e.key === 'Enter') {
			e.preventDefault();
			confirmSave();
		}
	}

	function deleteSaved(name: string, e: MouseEvent) {
		e.stopPropagation();
		e.preventDefault();
		searchStore.remove(name);
	}

	function openTopbar() {
		ui.searchOpen = true;
	}

	// Result-row display: authors → first name, subject fallback.
	function primaryAuthor(authors: string): string {
		const first = authors.split(/[,|]/)[0]?.trim() ?? '';
		const { name } = parseAddress(first);
		return name || first || authors;
	}
</script>

<!-- Fake-input trigger: full-width on mobile, centered + capped on desktop. -->
<button
	type="button"
	onclick={openTopbar}
	class="flex h-9 w-full max-w-xl items-center gap-2 rounded-md border bg-background px-3 text-sm text-muted-foreground transition-colors hover:bg-muted/50"
>
	<Search class="size-4 shrink-0" />
	<span class="min-w-0 flex-1 truncate text-left">Search mail…</span>
	<kbd
		class="pointer-events-none hidden rounded border bg-muted px-1.5 py-0.5 font-mono text-[11px] text-muted-foreground select-none sm:inline"
	>
		/
	</kbd>
</button>

<Command.Dialog
	bind:open={ui.searchOpen}
	bind:value={selectedValue}
	shouldFilter={false}
	loop
	class={cn(
		// Mobile (below sm): full-screen overlay per the Mobile v1 search frame —
		// pinned to all edges, no rounding, no transform. Desktop (sm and up):
		// the original centered, capped, rounded dialog.
		'inset-0 top-0 left-0 h-svh max-h-svh w-svw max-w-none translate-x-0 translate-y-0 rounded-none',
		'sm:inset-auto sm:top-1/3 sm:left-1/2 sm:h-auto sm:max-h-[85vh] sm:w-full sm:max-w-2xl sm:-translate-x-1/2 sm:rounded-xl!'
	)}
	title="Search mail"
	description="Search your mail with notmuch query syntax."
>
	<!-- Keep the query field and its controls in one compact row. On mobile a
	     leading back arrow dismisses the full-screen overlay; on desktop the row
	     starts directly with the search field. Command.Input's autofocus waits
	     for the portalled input to mount, so the first click is ready to type. -->
	<div class="flex items-center gap-1 border-b p-1.5">
		<button
			type="button"
			aria-label="Back"
			onclick={close}
			class="mr-0.5 inline-flex size-7 items-center justify-center rounded-md text-foreground transition-colors hover:bg-accent sm:hidden"
		>
			<ArrowLeft class="size-[19px]" />
		</button>

		{#if ui.searchMode === 'query'}
			<Command.Input
				autofocus
				bind:ref={inputEl}
				bind:value={query}
				wrapperClass="min-w-0 flex-1 p-0"
				class="font-mono text-[13px]"
				placeholder="Search — notmuch syntax (from:, tag:, date:..)"
			/>
		{:else}
			<button
				type="button"
				aria-label="Query search"
				onclick={() => setMode('query')}
				class="inline-flex size-7 items-center justify-center rounded-md text-muted-foreground transition-colors hover:bg-accent hover:text-accent-foreground"
			>
				<Search class="size-4" />
			</button>
			<span class="min-w-0 flex-1 px-1 text-sm font-medium">Filter mail</span>
		{/if}

		<button
			type="button"
			aria-label="Filter builder"
			aria-pressed={ui.searchMode === 'builder'}
			onclick={() => setMode('builder')}
			class="inline-flex size-7 items-center justify-center rounded-md text-muted-foreground transition-colors hover:bg-accent hover:text-accent-foreground aria-pressed:bg-accent aria-pressed:text-foreground"
		>
			<SlidersHorizontal class="size-4" />
		</button>
	</div>

	{#if ui.searchMode === 'query'}
	<Command.List class="max-h-none flex-1 sm:max-h-[min(60vh,28rem)] sm:flex-none">
		{#if hasQuery}
			{#if addrMatch && addrSuggestions.length}
				<!-- Address completion for a trailing from:/to: token. -->
				<Command.Group heading="Contacts">
					{#each addrSuggestions as s (s.source + s.email)}
						<Command.Item
							value={`addr:${s.email}`}
							onSelect={() => completeAddress(s.email)}
							class="gap-2"
						>
							{#if s.source === 'contact'}
								<UserRound class="size-4 shrink-0 text-muted-foreground" />
							{:else}
								<History class="size-4 shrink-0 text-muted-foreground" />
							{/if}
							<span class="flex min-w-0 flex-1 flex-col">
								{#if s.name && s.name !== s.email}
									<span class="truncate text-foreground">{s.name}</span>
									<span class="truncate text-xs text-muted-foreground">{s.email}</span>
								{:else}
									<span class="truncate text-foreground">{s.email}</span>
								{/if}
							</span>
						</Command.Item>
					{/each}
				</Command.Group>
				<Command.Separator />
			{/if}
			<!-- Live results for the current raw query. -->
			<Command.Group heading="Results">
				<!-- Default Enter target: run the full query in the list view. -->
				<Command.Item value="submit:all" onSelect={() => runFullSearch()} class="gap-2">
					<Search class="size-4 text-muted-foreground" />
					<span class="min-w-0 flex-1 truncate">
						Search all mail for
						<span class="font-medium text-foreground">{trimmedQuery}</span>
					</span>
					{#if searching}
						<LoaderCircle class="size-3.5 shrink-0 animate-spin text-muted-foreground" />
					{:else}
						<Command.Shortcut class="flex items-center gap-1">
							<CornerDownLeft class="size-3" /> enter
						</Command.Shortcut>
					{/if}
				</Command.Item>

				{#if searchError}
					<div
						class="flex items-center gap-2 px-2 py-3 text-sm text-destructive"
						role="alert"
					>
						<TriangleAlert class="size-4 shrink-0" />
						<span>{searchError}</span>
					</div>
				{:else if results.length > 0}
					{#each results as r (r.thread)}
						<Command.Item
							value={`result:${r.thread}`}
							onSelect={() => openThread(r)}
						>
							<div class="flex min-w-0 flex-1 flex-col gap-0.5">
								<span class="truncate font-medium text-foreground">
									{r.subject || '(no subject)'}
								</span>
								<span class="truncate text-xs text-muted-foreground">
									{primaryAuthor(r.authors)}{#if r.total > 1}
										· {r.total}{/if}
									· {listTime(r.timestamp) || r.date_relative}
								</span>
							</div>
						</Command.Item>
					{/each}
				{:else if searching}
					<div class="flex items-center gap-2 px-2 py-3 text-sm text-muted-foreground">
						<LoaderCircle class="size-4 shrink-0 animate-spin" />
						<span>Searching…</span>
					</div>
				{:else}
					<div class="px-2 py-3 text-sm text-muted-foreground">No matching mail.</div>
				{/if}
			</Command.Group>

			<Command.Separator />
			<Command.Item
				value="save:current"
				onSelect={openSaveDialog}
				class="gap-2 text-muted-foreground"
			>
				<BookmarkPlus class="size-4 shrink-0" />
				<span>Save this search…</span>
			</Command.Item>
		{:else}
			<!-- Empty input: syntax helpers, recent, and saved searches. -->
			<Command.Group heading="Syntax">
				<div class="flex flex-wrap gap-1.5 px-1 py-1.5">
					{#each SYNTAX_TOKENS as tok (tok.insert)}
						<button
							type="button"
							title={tok.hint}
							onclick={() => insertToken(tok.insert)}
							class="inline-flex items-center rounded-md border border-input bg-background px-2 py-1 font-mono text-[13px] text-foreground transition-colors hover:bg-accent hover:text-accent-foreground"
						>
							{tok.label}
						</button>
					{/each}
				</div>
			</Command.Group>

			{#if searchStore.recent.length > 0}
				<Command.Separator />
				<Command.Group heading="Recent">
					{#each searchStore.recent as q, i (q + i)}
						<Command.Item value={`recent:${i}`} onSelect={() => runFullSearch(q)} class="gap-2">
							<Clock class="size-4 shrink-0 text-muted-foreground" />
							<span class="min-w-0 flex-1 truncate font-mono text-[13px]">{q}</span>
						</Command.Item>
					{/each}
				</Command.Group>
			{/if}

			{#if searchStore.saved.length > 0}
				<Command.Separator />
				<Command.Group heading="Saved">
					{#each searchStore.saved as s (s.name)}
						<!--
						  The delete button must NOT be a descendant of the option
						  element (invalid interactive nesting). We render the
						  Command.Item as a plain <div> via its child snippet and put
						  the delete affordance as a SIBLING inside the flex row.
						-->
						<div class="group relative flex items-center">
							<Command.Item value={`saved:${s.name}`} onSelect={() => runFullSearch(s.query)} class="flex-1 gap-2 pr-9">
								{#snippet child({ props })}
									<div {...props}>
										<Bookmark class="size-4 shrink-0 text-muted-foreground" />
										<div class="flex min-w-0 flex-1 flex-col">
											<span class="truncate text-foreground">{s.name}</span>
											<span class="truncate font-mono text-[13px] text-muted-foreground">{s.query}</span>
										</div>
									</div>
								{/snippet}
							</Command.Item>
							<button
								type="button"
								aria-label={`Delete saved search ${s.name}`}
								onclick={(e) => deleteSaved(s.name, e)}
								class="absolute right-1 shrink-0 rounded-sm p-1 text-muted-foreground opacity-0 transition-opacity hover:bg-background hover:text-foreground focus:opacity-100 focus:outline-none group-hover:opacity-100 group-has-[[data-selected]]:opacity-100"
							>
								<X class="size-3.5" />
							</button>
						</div>
					{/each}
				</Command.Group>
			{/if}

			{#if searchStore.recent.length === 0 && searchStore.saved.length === 0}
				<div class="px-3 py-4 text-center text-xs text-muted-foreground">
					Type a query, or tap a token above. Try
					<span class="font-mono text-foreground">tag:unread</span> or
					<span class="font-mono text-foreground">from:alice</span>.
				</div>
			{/if}
		{/if}
	</Command.List>
	{:else}
	<!-- Filter builder: field-based query construction (compiles to notmuch). -->
	<form
		class="flex flex-col"
		onsubmit={(e) => {
			e.preventDefault();
			runBuilderSearch();
		}}
	>
		<div class="flex flex-col gap-2.5 px-4 py-3.5">
			<!-- Account -->
			<div class="flex items-center gap-3">
				<label for="fb-account" class="w-[74px] shrink-0 text-right text-xs text-muted-foreground">
					Account
				</label>
				<Select.Root type="single" bind:value={bAccount}>
					<Select.Trigger id="fb-account" class="h-[34px] w-full text-[13px]">
						{bAccountLabel}
					</Select.Trigger>
					<Select.Content>
						{#each ACCOUNT_OPTIONS as opt (opt.value)}
							<Select.Item value={opt.value} label={opt.label}>{opt.label}</Select.Item>
						{/each}
					</Select.Content>
				</Select.Root>
			</div>

			<!-- From -->
			<div class="flex items-center gap-3">
				<label for="fb-from" class="w-[74px] shrink-0 text-right text-xs text-muted-foreground">
					From
				</label>
				<AddressAutocomplete
					id="fb-from"
					single
					bind:value={bFrom}
					placeholder="name or email…"
					aria-label="From"
					class="h-[34px] flex-1 text-[13px]"
				/>
			</div>

			<!-- Subject -->
			<div class="flex items-center gap-3">
				<label for="fb-subject" class="w-[74px] shrink-0 text-right text-xs text-muted-foreground">
					Subject
				</label>
				<Input
					id="fb-subject"
					bind:value={bSubject}
					placeholder="contains…"
					class="h-[34px] flex-1 text-[13px]"
				/>
			</div>

			<!-- Status pills -->
			<div class="flex items-start gap-3">
				<span class="w-[74px] shrink-0 pt-1.5 text-right text-xs text-muted-foreground">Status</span>
				<div class="flex flex-1 flex-wrap gap-2">
					<button
						type="button"
						aria-pressed={bUnread}
						onclick={() => (bUnread = !bUnread)}
						class="inline-flex h-[30px] items-center gap-1.5 rounded-full border px-[11px] text-xs transition-colors {bUnread
							? 'border-foreground font-medium text-foreground'
							: 'border-input text-muted-foreground'}"
					>
						{#if bUnread}<Check class="size-3.5" />{/if}
						Unread
					</button>
					<button
						type="button"
						aria-pressed={bFlagged}
						onclick={() => (bFlagged = !bFlagged)}
						class="inline-flex h-[30px] items-center gap-1.5 rounded-full border px-[11px] text-xs transition-colors {bFlagged
							? 'border-foreground font-medium text-foreground'
							: 'border-input text-muted-foreground'}"
					>
						{#if bFlagged}<Check class="size-3.5" />{/if}
						Flagged
					</button>
					<button
						type="button"
						aria-pressed={bAttachment}
						onclick={() => (bAttachment = !bAttachment)}
						class="inline-flex h-[30px] items-center gap-1.5 rounded-full border px-[11px] text-xs transition-colors {bAttachment
							? 'border-foreground font-medium text-foreground'
							: 'border-input text-muted-foreground'}"
					>
						{#if bAttachment}<Check class="size-3.5" />{/if}
						Has attachment
					</button>
				</div>
			</div>
		</div>

		<div class="flex items-center border-t px-4 py-3">
			<Button type="submit" disabled={!builderQuery.trim()} class="h-9 gap-1.5 px-4">
				<Search class="size-4" />
				Search
			</Button>
		</div>
	</form>
	{/if}
</Command.Dialog>

<!-- Save-current-search prompt. Nested Dialog above the Command Dialog. -->
<Dialog.Root bind:open={saveOpen}>
	<Dialog.Content class="sm:max-w-sm">
		<Dialog.Header>
			<Dialog.Title>Save search</Dialog.Title>
			<Dialog.Description>
				Give this query a name. It appears under Saved in the search bar.
			</Dialog.Description>
		</Dialog.Header>
		<div class="flex flex-col gap-3">
			<Input
				bind:ref={saveNameEl}
				bind:value={saveName}
				placeholder="e.g. Unread from boss"
				onkeydown={onSaveKeydown}
			/>
			<div
				class="truncate rounded-md bg-muted px-2 py-1.5 font-mono text-xs text-muted-foreground"
				title={trimmedQuery}
			>
				{trimmedQuery}
			</div>
		</div>
		<Dialog.Footer>
			<Button variant="ghost" onclick={() => (saveOpen = false)}>Cancel</Button>
			<Button onclick={confirmSave} disabled={!saveName.trim()}>Save</Button>
		</Dialog.Footer>
	</Dialog.Content>
</Dialog.Root>
