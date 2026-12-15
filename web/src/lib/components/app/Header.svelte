<script lang="ts">
	import { page } from '$app/state';
	import { ui } from '#lib/stores/ui.svelte.ts';
	import { mail } from '#lib/stores/mail.svelte.ts';
	import { accounts } from '#lib/stores/accounts.svelte.ts';
	import type { AccountFilter } from '#lib/types.ts';
	import { Button } from '#lib/components/ui/button/index.ts';
	import * as DropdownMenu from '#lib/components/ui/dropdown-menu/index.ts';
	import SearchBar from './SearchBar.svelte';
	import SyncStatus from './SyncStatus.svelte';
	import ThemeToggle from './ThemeToggle.svelte';
	import Menu from '@lucide/svelte/icons/menu';
	import Search from '@lucide/svelte/icons/search';
	import SlidersHorizontal from '@lucide/svelte/icons/sliders-horizontal';
	import ChevronDown from '@lucide/svelte/icons/chevron-down';
	import Check from '@lucide/svelte/icons/check';
	import RefreshCw from '@lucide/svelte/icons/refresh-cw';

	// The merged mobile top bar (change 4) hosts the list's folder title + select
	// + refresh, but only on the list route ('/'). Thread/compose keep their own
	// topbars, so those list-only affordances are hidden elsewhere.
	const isListRoute = $derived(page.url.pathname === '/');
	// Folder title shown centered on mobile. Search views read "Search".
	const listTitle = $derived(mail.q.trim() ? 'Search' : mail.viewTitle);

	// The centered trigger opens the search dialog (ui.searchOpen). The
	// sliders-horizontal end-icon opens it directly in filter-builder mode:
	// set ui.searchMode = 'builder' (added to the ui store by the search agent)
	// and stop propagation so the whole-button click doesn't also fire.
	function openSearch() {
		ui.searchOpen = true;
	}

	function openBuilder(e: MouseEvent) {
		e.stopPropagation();
		ui.searchMode = 'builder';
		ui.searchOpen = true;
	}

	// Mobile account-scope pill: N-account driven (All + one entry per account
	// from the runtime accounts store — one per configured account). Reflects the
	// URL-backed mail.account filter and writes it through mail.setView, so it
	// stays in sync with the sidebar's segmented control.
	const scopeOptions = $derived<{ id: AccountFilter; label: string }[]>([
		{ id: 'all', label: 'All' },
		...accounts.list.map((a) => ({ id: a.tag, label: a.short_label }))
	]);
	const currentScopeLabel = $derived(
		scopeOptions.find((o) => o.id === mail.account)?.label ?? 'All'
	);
</script>

<header
	class="relative flex h-[52px] flex-shrink-0 items-center gap-2 border-b border-border/60 px-3.5"
>
	<!-- Mobile burger opens the Sheet sidebar. -->
	<Button
		variant="ghost"
		size="icon-sm"
		class="relative z-10 text-muted-foreground md:hidden"
		aria-label="Open menu"
		onclick={() => (ui.sidebarOpen = true)}
	>
		<Menu class="size-4" />
	</Button>


	<!-- Centered search trigger: absolutely centered on desktop, capped at 560px.
	     Whole button opens the dialog; the sliders end-icon opens builder mode. -->
	<div
		class="pointer-events-none absolute inset-x-3.5 hidden justify-center md:flex"
	>
		<button
			type="button"
			onclick={openSearch}
			class="pointer-events-auto flex h-9 w-full max-w-[560px] items-center gap-2 rounded-lg border bg-background px-3 text-sm text-muted-foreground transition-colors hover:bg-muted/50"
		>
			<Search class="size-4 shrink-0" />
			<span class="min-w-0 flex-1 truncate text-left">Search mail…</span>
			<span
				role="button"
				tabindex="-1"
				aria-label="Filter builder"
				title="Filter builder"
				onclick={openBuilder}
				onkeydown={(e) => {
					if (e.key === 'Enter' || e.key === ' ') openBuilder(e as unknown as MouseEvent);
				}}
				class="flex shrink-0 items-center justify-center rounded-sm p-0.5 text-muted-foreground transition-colors hover:text-foreground"
			>
				<SlidersHorizontal class="size-[15px]" />
			</span>
		</button>
	</div>

	<!-- Mobile account-scope pill: "All ▾" (current filter). N-account menu. -->
	<DropdownMenu.Root>
		<DropdownMenu.Trigger>
			{#snippet child({ props })}
				<button
					{...props}
					type="button"
					title="Account scope"
					class="relative z-10 inline-flex h-9 items-center gap-1.5 rounded-lg pr-2 pl-2.5 text-base font-semibold text-foreground transition-colors hover:bg-muted/50 md:hidden"
				>
					{currentScopeLabel}
					<ChevronDown class="size-4 text-muted-foreground" />
				</button>
			{/snippet}
		</DropdownMenu.Trigger>
		<DropdownMenu.Content align="start" class="w-44">
			{#each scopeOptions as opt (opt.id)}
				<DropdownMenu.Item onSelect={() => mail.setView({ account: opt.id })}>
					<span class="flex-1">{opt.label}</span>
					{#if mail.account === opt.id}
						<Check class="size-4 text-muted-foreground" />
					{/if}
				</DropdownMenu.Item>
			{/each}
		</DropdownMenu.Content>
	</DropdownMenu.Root>

	<!-- Mobile folder title: a flex child, so it centers RELATIVELY in the
	     whitespace between the scope pill and the action icons (not in the
	     absolute bar center). Doubles as the spacer. List route only. -->
	{#if isListRoute}
		<h1
			class="min-w-0 flex-1 truncate px-1 text-center text-[15px] font-semibold tracking-tight md:hidden"
		>
			{listTitle}
		</h1>
	{:else}
		<div class="flex-1 md:hidden"></div>
	{/if}

	<!-- Mobile list-route refresh. Selection is entered by swiping a row, which
	     keeps this already-dense top bar focused on navigation and discovery. -->
	{#if isListRoute}
		<Button
			variant="ghost"
			size="icon-sm"
			class="relative z-10 text-muted-foreground md:hidden"
			aria-label="Sync now"
			title="Sync now"
			disabled={mail.loading || mail.syncing}
			onclick={() => void mail.forceSync()}
		>
			<RefreshCw class={mail.loading || mail.syncing ? 'size-[16px] animate-spin' : 'size-[16px]'} />
		</Button>
	{/if}

	<!-- Mobile search icon button → opens the search dialog. -->
	<Button
		variant="ghost"
		size="icon-sm"
		class="relative z-10 text-muted-foreground md:hidden"
		aria-label="Search"
		title="Search"
		onclick={openSearch}
	>
		<Search class="size-[19px]" />
	</Button>

	<!-- Search dialog (headless here: SearchBar owns the Command.Dialog). The
	     search agent renders the dialog; its own inline trigger button is
	     superseded by this header's trigger. -->
	<div class="hidden"><SearchBar /></div>

	<div class="relative z-10 flex items-center gap-0.5 md:ml-auto">
		<SyncStatus />
		<!-- Theme toggle is desktop-only; the mobile topbar mirrors the prototype
		     (menu · scope · search · sync). Theme still switchable in the Sheet. -->
		<div class="hidden md:block">
			<ThemeToggle />
		</div>
	</div>
</header>
