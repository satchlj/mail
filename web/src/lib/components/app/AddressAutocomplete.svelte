<script lang="ts">
	// Inline address autocomplete for comma-separated recipient entry. Wraps a
	// text Input; as the user types, it completes the CURRENT token (the text
	// after the last comma) against api.suggestContacts (debounced 200ms). A
	// popover-style dropdown, anchored under the input, lists a "Contacts" group
	// then a "From your mail" group; ArrowUp/Down + Enter navigate/accept, Escape
	// closes without bubbling (so it doesn't trip the host dialog/form Escape),
	// and clicking a row accepts it. Accepting replaces the current token with the
	// BARE email + ", " — bare emails keep the server's comma-splitting safe.
	//
	// The dropdown is a plain absolutely-positioned element (not the bits-ui
	// Popover) so it never steals focus from the input: the input keeps focus the
	// whole time, which is what inline typeaheads need.

	import { tick } from 'svelte';
	import { api, type ContactSuggestion } from '#lib/api.ts';
	import { cn } from '#lib/utils.ts';
	import UserRound from '@lucide/svelte/icons/user-round';
	import History from '@lucide/svelte/icons/history';

	let {
		value = $bindable(''),
		single = false,
		id = undefined,
		placeholder = undefined,
		class: className = undefined,
		'aria-label': ariaLabel = undefined,
		ref = $bindable<HTMLInputElement | null>(null),
		disabled = false,
		onkeydown: hostKeydown = undefined
	}: {
		/** Bindable field value (comma-separated addresses, or a single address). */
		value?: string;
		/** Single-address mode: accepting sets the WHOLE field to the email. */
		single?: boolean;
		id?: string;
		placeholder?: string;
		class?: string;
		'aria-label'?: string;
		ref?: HTMLInputElement | null;
		disabled?: boolean;
		/** Host keydown handler (runs after our navigation logic, if not consumed). */
		onkeydown?: (e: KeyboardEvent) => void;
	} = $props();

	const DEBOUNCE_MS = 200;
	const LIMIT = 8;

	let open = $state(false);
	let suggestions = $state<ContactSuggestion[]>([]);
	let activeIndex = $state(0);
	let listboxId = `addr-ac-${Math.random().toString(36).slice(2, 8)}`;

	let debounceTimer: ReturnType<typeof setTimeout> | null = null;
	// Monotonic token: a slow in-flight request must not clobber a newer one.
	let token = 0;

	/** Offset in `value` where the current (last) token begins. */
	function tokenStart(): number {
		const comma = value.lastIndexOf(',');
		return comma === -1 ? 0 : comma + 1;
	}

	/** The current token text (after the last comma), untrimmed. */
	function currentToken(): string {
		return value.slice(tokenStart());
	}

	function cancelDebounce() {
		if (debounceTimer) {
			clearTimeout(debounceTimer);
			debounceTimer = null;
		}
	}

	async function fetchSuggestions(q: string) {
		const mine = ++token;
		try {
			const res = await api.suggestContacts(q, LIMIT);
			if (mine !== token) return; // superseded
			// Contacts first, then history — both already ranked/deduped server-side.
			const merged = [...res.contacts, ...res.history];
			suggestions = merged;
			activeIndex = 0;
			open = merged.length > 0;
		} catch {
			if (mine !== token) return;
			suggestions = [];
			open = false;
		}
	}

	/** Kick off a debounced suggest for the current token. */
	function scheduleFetch() {
		cancelDebounce();
		const q = currentToken().trim();
		debounceTimer = setTimeout(() => void fetchSuggestions(q), DEBOUNCE_MS);
	}

	function oninput() {
		scheduleFetch();
	}

	function onfocus() {
		// Focusing an empty token may surface top suggestions.
		scheduleFetch();
	}

	function onblur() {
		// Delay so a mousedown on a row (which fires before blur) can accept first.
		setTimeout(() => {
			open = false;
		}, 120);
	}

	/** Replace the current token with the chosen bare email. */
	async function accept(s: ContactSuggestion) {
		if (single) {
			value = s.email;
		} else {
			const start = tokenStart();
			const before = value.slice(0, start);
			// Preserve a single leading space after a comma for readability.
			const prefix = before.length && !/\s$/.test(before) ? `${before} ` : before;
			value = `${prefix}${s.email}, `;
		}
		open = false;
		suggestions = [];
		cancelDebounce();
		token++; // invalidate any in-flight fetch
		await tick();
		ref?.focus();
		// Caret to end so typing continues the next token.
		const end = value.length;
		ref?.setSelectionRange(end, end);
	}

	function onkeydown(e: KeyboardEvent) {
		if (open && suggestions.length) {
			if (e.key === 'ArrowDown') {
				e.preventDefault();
				activeIndex = (activeIndex + 1) % suggestions.length;
				scrollActiveIntoView();
				return;
			}
			if (e.key === 'ArrowUp') {
				e.preventDefault();
				activeIndex = (activeIndex - 1 + suggestions.length) % suggestions.length;
				scrollActiveIntoView();
				return;
			}
			if (e.key === 'Enter') {
				e.preventDefault();
				void accept(suggestions[activeIndex]);
				return;
			}
			if (e.key === 'Escape') {
				// Close our dropdown WITHOUT letting the host dialog/form see Escape.
				e.preventDefault();
				e.stopPropagation();
				open = false;
				return;
			}
		}
		// Not consumed — let the host handle it (Cmd+Enter send, etc.).
		hostKeydown?.(e);
	}

	let listEl = $state<HTMLDivElement | null>(null);
	function scrollActiveIntoView() {
		void tick().then(() => {
			listEl
				?.querySelector<HTMLElement>(`[data-idx="${activeIndex}"]`)
				?.scrollIntoView({ block: 'nearest' });
		});
	}

	// Index at which the history group begins (for the group heading divider).
	const firstHistoryIndex = $derived(suggestions.findIndex((s) => s.source === 'history'));
	const hasContacts = $derived(suggestions.some((s) => s.source === 'contact'));
</script>

<div class="relative">
	<input
		bind:this={ref}
		bind:value
		{id}
		{placeholder}
		{disabled}
		type="text"
		autocomplete="off"
		autocapitalize="off"
		autocorrect="off"
		spellcheck="false"
		role="combobox"
		aria-expanded={open}
		aria-autocomplete="list"
		aria-controls={listboxId}
		aria-activedescendant={open && suggestions.length ? `${listboxId}-${activeIndex}` : undefined}
		aria-label={ariaLabel}
		{oninput}
		{onfocus}
		{onblur}
		{onkeydown}
		class={cn(
			'flex h-9 w-full min-w-0 rounded-md border border-input bg-transparent px-3 py-1 text-base shadow-xs transition-[color,box-shadow] outline-none selection:bg-primary selection:text-primary-foreground placeholder:text-muted-foreground focus-visible:border-ring focus-visible:ring-[3px] focus-visible:ring-ring/50 disabled:cursor-not-allowed disabled:opacity-50 md:text-sm',
			className
		)}
	/>

	{#if open && suggestions.length}
		<div
			bind:this={listEl}
			id={listboxId}
			role="listbox"
			class="absolute left-0 top-full z-50 mt-1 max-h-64 w-full min-w-[16rem] overflow-y-auto rounded-md border bg-popover p-1 text-popover-foreground shadow-md"
		>
			{#if hasContacts}
				<div class="px-2 pb-1 pt-1.5 text-[11px] font-medium uppercase tracking-wide text-muted-foreground">
					Contacts
				</div>
			{/if}
			{#each suggestions as s, i (s.source + s.email + i)}
				{#if i === firstHistoryIndex}
					<div class="px-2 pb-1 pt-2 text-[11px] font-medium uppercase tracking-wide text-muted-foreground">
						From your mail
					</div>
				{/if}
				<button
					type="button"
					role="option"
					id={`${listboxId}-${i}`}
					data-idx={i}
					aria-selected={i === activeIndex}
					onmousedown={(e) => {
						// Prevent the input's blur so focus stays put through accept.
						e.preventDefault();
						void accept(s);
					}}
					onmousemove={() => (activeIndex = i)}
					class={cn(
						'flex w-full items-center gap-2 rounded-sm px-2 py-1.5 text-left text-sm outline-none',
						i === activeIndex && 'bg-accent text-accent-foreground'
					)}
				>
					{#if s.source === 'contact'}
						<UserRound class="size-4 shrink-0 text-muted-foreground" />
					{:else}
						<History class="size-4 shrink-0 text-muted-foreground" />
					{/if}
					<span class="flex min-w-0 flex-1 flex-col">
						{#if s.name && s.name !== s.email}
							<span class="truncate">{s.name}</span>
							<span class="truncate text-xs text-muted-foreground">{s.email}</span>
						{:else}
							<span class="truncate">{s.email}</span>
						{/if}
					</span>
				</button>
			{/each}
		</div>
	{/if}
</div>
