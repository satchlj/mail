<script lang="ts">
	import { onMount } from 'svelte';
	import { toast } from '#lib/toast.ts';
	import { api, ApiError } from '#lib/api.ts';
	import type { BlockedSender } from '#lib/types.ts';
	import { fullDate } from '#lib/format.ts';

	import { Button } from '#lib/components/ui/button/index.ts';
	import { Input } from '#lib/components/ui/input/index.ts';
	import { Skeleton } from '#lib/components/ui/skeleton/index.ts';
	import Loader from '@lucide/svelte/icons/loader-circle';
	import X from '@lucide/svelte/icons/x';

	let blocked = $state<BlockedSender[] | null>(null);
	let blockedError = $state<string | null>(null);
	let removing = $state<Set<string>>(new Set());
	let newPattern = $state('');
	let adding = $state(false);

	async function loadBlocked() {
		blockedError = null;
		try {
			blocked = (await api.blocklist()).blocked;
		} catch (e) {
			blockedError = e instanceof ApiError ? e.detail : 'Failed to load blocked senders';
		}
	}

	onMount(loadBlocked);

	async function unblock(pattern: string) {
		if (removing.has(pattern)) return;
		removing = new Set([...removing, pattern]);
		try {
			blocked = (await api.unblock([pattern])).blocked;
		} catch (e) {
			toast.error('Failed to unblock', {
				description: e instanceof ApiError ? e.detail : 'Please try again.'
			});
		} finally {
			const next = new Set(removing);
			next.delete(pattern);
			removing = next;
		}
	}

	async function addBlocked(e: SubmitEvent) {
		e.preventDefault();
		const pattern = newPattern.trim();
		if (!pattern || adding) return;
		adding = true;
		try {
			blocked = (await api.block({ patterns: [pattern], apply_existing: false })).blocked;
			newPattern = '';
		} catch (err) {
			toast.error('Could not block', {
				description: err instanceof ApiError ? err.detail : 'Please try again.'
			});
		} finally {
			adding = false;
		}
	}
</script>

<section
	class="flex flex-col gap-3 rounded-xl border bg-card p-4 text-card-foreground shadow-sm"
	aria-labelledby="blocked-senders-title"
>
	<div class="flex flex-col gap-0.5">
		<span id="blocked-senders-title" class="text-sm font-semibold">Blocked senders</span>
		<span class="text-xs text-muted-foreground">
			Mail from these goes straight to Spam. <span class="font-mono">*</span> matches anything;
			<span class="font-mono">x.com</span> blocks the whole domain. Removing one doesn’t
			move mail back out of Spam.
		</span>
	</div>

	{#if blockedError}
		<div class="flex items-center gap-2 text-xs text-muted-foreground">
			<span class="min-w-0 flex-1">{blockedError}</span>
			<Button variant="outline" size="sm" onclick={loadBlocked}>Retry</Button>
		</div>
	{:else if blocked === null}
		<Skeleton class="h-8 w-full" />
	{:else if blocked.length === 0}
		<p class="text-xs text-muted-foreground">
			No blocked senders. Block someone from a message’s ⋮ menu or by right-clicking it in
			the list.
		</p>
	{:else}
		<ul class="-mx-1 flex flex-col">
			{#each blocked as entry (entry.pattern)}
				<li class="flex items-center gap-2 rounded-md px-1 py-1 hover:bg-accent/50">
					<span class="min-w-0 flex-1 truncate font-mono text-[13px]">{entry.pattern}</span>
					<span
						class="hidden shrink-0 text-xs text-muted-foreground tabular-nums sm:inline"
						title={fullDate(entry.created_at)}
					>
						{new Date(entry.created_at * 1000).toLocaleDateString()}
					</span>
					<Button
						variant="ghost"
						size="icon-sm"
						class="size-7 shrink-0 text-muted-foreground"
						aria-label={`Unblock ${entry.pattern}`}
						title="Unblock"
						disabled={removing.has(entry.pattern)}
						onclick={() => unblock(entry.pattern)}
					>
						<X class="size-4" />
					</Button>
				</li>
			{/each}
		</ul>
	{/if}

	<form class="flex gap-2" onsubmit={addBlocked}>
		<Input
			bind:value={newPattern}
			placeholder="name@example.com, example.com, *@*.example.com"
			aria-label="Sender or pattern to block"
			autocomplete="off"
			class="font-mono text-[13px]"
		/>
		<Button type="submit" variant="outline" disabled={!newPattern.trim() || adding}>
			{#if adding}
				<Loader class="size-4 animate-spin" />
			{/if}
			Block
		</Button>
	</form>
</section>
