<script lang="ts">
	import { mail } from '#lib/stores/mail.svelte.ts';
	import { accounts } from '#lib/stores/accounts.svelte.ts';
	import { connection } from '#lib/stores/connection.svelte.ts';
	import { Button } from '#lib/components/ui/button/index.ts';
	import type { AccountMeta, SyncState } from '#lib/types.ts';
	import { relativeTime, fullDate } from '#lib/format.ts';
	import * as Popover from '#lib/components/ui/popover/index.ts';
	import { cn } from '#lib/utils.ts';
	import CircleCheck from '@lucide/svelte/icons/circle-check';
	import RefreshCw from '@lucide/svelte/icons/refresh-cw';
	import CircleAlert from '@lucide/svelte/icons/circle-alert';
	import CloudOff from '@lucide/svelte/icons/cloud-off';
	import WifiOff from '@lucide/svelte/icons/wifi-off';

	// Staleness thresholds (seconds) against last successful sync.
	const FRESH = 10 * 60; // < 10m → fresh
	const STALE = 60 * 60; // < 1h → falling behind, else error

	type Level = 'ok' | 'stale' | 'error' | 'unknown';

	const health = $derived(mail.health);
	// Can't reach the server: the last-known sync state below may be stale.
	const problem = $derived(connection.problem);
	let retrying = $state(false);

	async function retry() {
		retrying = true;
		try {
			await mail.checkConnection();
		} finally {
			retrying = false;
		}
	}
	const now = $derived(health?.now ?? Math.floor(Date.now() / 1000));

	interface AccountStatus {
		account: AccountMeta;
		level: Level;
		state: SyncState | undefined;
	}

	function levelFor(state: SyncState | undefined, nowSec: number): Level {
		if (!state) return 'unknown';
		// A non-zero last_exit on the most recent attempt = failing.
		const attempted = state.last_attempt ?? 0;
		const succeeded = state.last_success ?? 0;
		if (state.last_exit && state.last_exit !== 0 && attempted > succeeded) {
			return 'error';
		}
		if (!succeeded) return 'unknown';
		const age = nowSec - succeeded;
		if (age < FRESH) return 'ok';
		if (age < STALE) return 'stale';
		return 'error';
	}

	const statuses = $derived<AccountStatus[]>(
		accounts.list.map((account) => ({
			account,
			state: health?.accounts?.[account.name],
			level: levelFor(health?.accounts?.[account.name], now)
		}))
	);

	// Overall = worst across accounts (error > stale > unknown > ok).
	const rank: Record<Level, number> = { error: 3, stale: 2, unknown: 1, ok: 0 };
	const overall = $derived<Level>(
		statuses.reduce<Level>((worst, s) => (rank[s.level] > rank[worst] ? s.level : worst), 'ok')
	);

	// A sync is in flight/recent when an attempt is newer than the last success
	// (i.e. mbsync is currently running or just finished a not-yet-successful run)
	// and we're not in an outright error state.
	const syncing = $derived(
		statuses.some((s) => {
			const st = s.state;
			if (!st) return false;
			const attempted = st.last_attempt ?? 0;
			const succeeded = st.last_success ?? 0;
			return attempted > succeeded && s.level !== 'error';
		})
	);

	const overallLabel: Record<Level, string> = {
		ok: 'All accounts synced',
		stale: 'Sync is falling behind',
		error: 'Sync problem',
		unknown: 'Sync status unknown'
	};

	// Monochrome icon: circle-check when fresh, refresh-cw (spinning) when a sync
	// is in flight/recent, circle-alert when stale/error. No color — muted fg.
	const Icon = $derived(
		problem
			? problem.kind === 'offline'
				? WifiOff
				: CloudOff
			: syncing
				? RefreshCw
				: overall === 'ok'
					? CircleCheck
					: CircleAlert
	);
	const spinning = $derived(syncing && !problem);
	const iconClass = $derived(cn('size-[17px]', spinning && 'animate-spin'));
	const label = $derived(problem ? problem.title : overallLabel[overall]);
</script>

<Popover.Root>
	<Popover.Trigger>
		{#snippet child({ props })}
			<button
				{...props}
				type="button"
				class="inline-flex size-8 items-center justify-center rounded-md text-muted-foreground transition-colors hover:bg-muted hover:text-foreground"
				aria-label={label}
				title={label}
			>
				<Icon class={iconClass} />
			</button>
		{/snippet}
	</Popover.Trigger>
	<Popover.Content align="end" class="w-72 gap-3">
		<div class="flex items-center gap-2">
			<Icon class="size-4 text-muted-foreground {spinning ? 'animate-spin' : ''}" />
			<span class="text-sm font-medium">{label}</span>
		</div>
		{#if problem}
			<div class="flex flex-col gap-2 text-xs" data-testid="connection-problem">
				<p class="text-muted-foreground">{problem.detail}</p>
				<p class="text-muted-foreground">
					Since {relativeTime(Math.floor(problem.since / 1000))}{#if connection.lastOkAt}
						· last reached {relativeTime(Math.floor(connection.lastOkAt / 1000))}{/if}
				</p>
				<Button variant="outline" size="sm" class="self-start" disabled={retrying} onclick={retry}>
					{retrying ? 'Checking…' : 'Try again'}
				</Button>
			</div>
		{/if}
		<div class="flex flex-col gap-2.5">
			{#each statuses as s (s.account.name)}
				<div class="flex items-start justify-between gap-3 text-xs">
					<div class="flex flex-col">
						<span class="font-medium text-foreground">{s.account.label}</span>
						<span class="text-muted-foreground">{s.account.address}</span>
					</div>
					<div class="text-right text-muted-foreground">
						{#if s.state?.last_success}
							<span title={fullDate(s.state.last_success)}>
								{relativeTime(s.state.last_success)}
							</span>
						{:else}
							<span>never</span>
						{/if}
						{#if s.level === 'error'}
							<div class="text-destructive">last run failed</div>
						{:else if s.level === 'stale'}
							<div>falling behind</div>
						{/if}
					</div>
				</div>
			{/each}
		</div>
		{#if health}
			<div class="border-t pt-2 text-[11px] text-muted-foreground">
				{problem ? 'Last known: ' : ''}DB revision {health.db.revision} · {health.counts.inbox} in inbox
			</div>
		{:else}
			<div class="border-t pt-2 text-[11px] text-muted-foreground">Contacting server…</div>
		{/if}
	</Popover.Content>
</Popover.Root>
