<script lang="ts">
	import { goto } from '$app/navigation';
	import { page } from '$app/state';
	import { mail } from '#lib/stores/mail.svelte.ts';
	import { accounts } from '#lib/stores/accounts.svelte.ts';
	import { type Folder, type AccountFilter } from '#lib/types.ts';
	import { cn } from '#lib/utils.ts';
	import Inbox from '@lucide/svelte/icons/inbox';
	import MailOpen from '@lucide/svelte/icons/mail-open';
	import Star from '@lucide/svelte/icons/star';
	import Send from '@lucide/svelte/icons/send';
	import Mail from '@lucide/svelte/icons/mail';
	import FileText from '@lucide/svelte/icons/file-text';
	import OctagonAlert from '@lucide/svelte/icons/octagon-alert';
	import SquarePen from '@lucide/svelte/icons/square-pen';
	import SettingsIcon from '@lucide/svelte/icons/settings';
	import type { Component } from 'svelte';

	// Called after any nav action so the mobile Sheet can close itself.
	// `mobile` scales the drawer to the Mobile v1 prototype (44px rows / controls);
	// the desktop rail keeps its compact 34–38px sizing and passes mobile=false.
	let { onNavigate, mobile = false }: { onNavigate?: () => void; mobile?: boolean } =
		$props();

	// Icons per mockup: Inbox=inbox, Unread=mail-open, Flagged=star,
	// Sent=send, Drafts=file-text, All Mail=mail.
	const FOLDERS: { id: Folder; label: string; icon: Component }[] = [
		{ id: 'inbox', label: 'Inbox', icon: Inbox },
		{ id: 'unread', label: 'Unread', icon: MailOpen },
		{ id: 'flagged', label: 'Flagged', icon: Star },
		{ id: 'sent', label: 'Sent', icon: Send },
		{ id: 'drafts', label: 'Drafts', icon: FileText },
		{ id: 'all', label: 'All Mail', icon: Mail },
		// Quiet: no count, last in the list — it's for reviewing and "Not spam".
		{ id: 'spam', label: 'Spam', icon: OctagonAlert }
	];

	// Active folder highlight only applies when there is no active search.
	const activeFolder = $derived(mail.q.trim() ? null : mail.folder);
	const account = $derived(mail.account);
	const unread = $derived(mail.unreadCount);
	const drafts = $derived(mail.draftsCount);

	// Drafts is hidden until at least one saved draft exists.
	const visibleFolders = $derived(
		FOLDERS.filter((f) => f.id !== 'drafts' || (drafts ?? 0) > 0)
	);

	/** Per-folder count badge value (null = no badge). Inbox=unread, Drafts=total. */
	function badgeCount(id: Folder): number | null {
		if (id === 'inbox') return unread && unread > 0 ? unread : null;
		if (id === 'drafts') return drafts && drafts > 0 ? drafts : null;
		return null;
	}

	function selectFolder(id: Folder) {
		mail.setView({ folder: id, q: '' });
		onNavigate?.();
	}

	function selectAccount(id: AccountFilter) {
		mail.setView({ account: id });
	}

	function compose() {
		goto('/compose');
		onNavigate?.();
	}

	function openSettings() {
		goto('/settings');
		onNavigate?.();
	}

	// Bottom-anchored gear highlights while the /settings route is active. It's a
	// destination, not a folder, so it's kept visually quieter (muted, no badge).
	const onSettings = $derived(page.url.pathname === '/settings');

	// Account segmented control: All + one chip per configured account, labelled
	// by short_label, filter value = the account's notmuch tag. Built from the
	// runtime account list (one chip per account). Hidden until at least one
	// account has loaded, and hidden entirely for a single-account instance.
	const accountChips = $derived<{ id: AccountFilter; label: string }[]>([
		{ id: 'all', label: 'All' },
		...accounts.list.map((a) => ({ id: a.tag, label: a.short_label }))
	]);
	const showAccountControl = $derived(accounts.list.length > 1);
</script>

<div class={cn('flex h-full flex-col p-3', mobile ? 'gap-4' : 'gap-3.5')}>
	{#if showAccountControl}
		<!-- Account segmented control. With two accounts the three chips fill one
		     row exactly as before (flex-1). With more accounts (e.g., five chips)
		     they wrap to additional rows, each keeping a legible minimum width —
		     no horizontal overflow. -->
		<div class="flex flex-wrap items-center gap-1 rounded-lg bg-accent p-1">
			{#each accountChips as chip (chip.id)}
				{@const isActive = account === chip.id}
				<button
					type="button"
					onclick={() => selectAccount(chip.id)}
					aria-pressed={isActive}
					title={chip.label}
					class={cn(
						'min-w-0 flex-1 basis-[calc(33.333%-0.25rem)] truncate rounded-[5px] px-1 text-center text-xs whitespace-nowrap transition-colors',
						mobile ? 'py-[7px]' : 'py-[5px]',
						isActive
							? 'bg-background font-semibold text-foreground shadow-sm'
							: 'font-medium text-muted-foreground hover:text-foreground'
					)}
				>
					{chip.label}
				</button>
			{/each}
		</div>

		<div class="h-px bg-border"></div>
	{/if}

	<!-- Compose -->
	<button
		type="button"
		onclick={compose}
		class={cn(
			'flex w-full items-center justify-center gap-2 rounded-lg bg-primary font-medium text-primary-foreground transition-colors hover:bg-primary/90',
			mobile ? 'h-11 text-[15px]' : 'h-[38px] text-sm'
		)}
	>
		<SquarePen class={mobile ? 'size-[17px]' : 'size-4'} />
		Compose
	</button>

	<!-- Nav -->
	<nav class="flex flex-col gap-0.5">
		{#each visibleFolders as f (f.id)}
			{@const Icon = f.icon}
			{@const active = activeFolder === f.id}
			{@const badge = badgeCount(f.id)}
			<button
				type="button"
				onclick={() => selectFolder(f.id)}
				aria-current={active ? 'page' : undefined}
				class={cn(
					'flex items-center rounded-[7px] transition-colors',
					mobile ? 'h-11 gap-3.5 px-3 text-[15px]' : 'h-[34px] gap-3 px-2.5 text-[13px]',
					active
						? 'bg-accent font-semibold text-foreground'
						: 'text-muted-foreground hover:bg-accent/60 hover:text-foreground'
				)}
			>
				<Icon class={cn('shrink-0', mobile ? 'size-[18px]' : 'size-4', active ? 'text-foreground' : '')} />
				<span class="flex-1 text-left">{f.label}</span>
				{#if badge !== null}
					<span
						class={cn(
							'font-semibold tabular-nums text-foreground',
							mobile ? 'text-[13px]' : 'text-xs'
						)}
					>
						{badge > 999 ? '999+' : badge}
					</span>
				{/if}
			</button>
		{/each}
	</nav>

	<!-- Settings gear pinned to the bottom of the rail. mt-auto pushes it below
	     the nav; muted styling keeps it distinct from the folder entries above. -->
	<div class="mt-auto pt-2">
		<button
			type="button"
			onclick={openSettings}
			aria-current={onSettings ? 'page' : undefined}
			aria-label="Settings"
			class={cn(
				'flex w-full items-center rounded-[7px] transition-colors',
				mobile ? 'h-11 gap-3.5 px-3 text-[15px]' : 'h-[34px] gap-3 px-2.5 text-[13px]',
				onSettings
					? 'bg-accent font-semibold text-foreground'
					: 'text-muted-foreground hover:bg-accent/60 hover:text-foreground'
			)}
		>
			<SettingsIcon
				class={cn('shrink-0', mobile ? 'size-[18px]' : 'size-4', onSettings ? 'text-foreground' : '')}
			/>
			<span class="flex-1 text-left">Settings</span>
		</button>
	</div>
</div>
