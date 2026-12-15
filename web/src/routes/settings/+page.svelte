<script lang="ts">
	// Settings. One card per account (address read-only; editable display name,
	// label, short label) plus a default send-from picker. A single per-page PUT
	// saves everything; the Save button stays disabled until the form is dirty.
	// Independent feature cards (blocked senders, browser Gmail OAuth, Web Push)
	// live in their own components below.
	import { onMount } from 'svelte';
	import { goto } from '$app/navigation';
	import { toast } from '#lib/toast.ts';

	import { api, ApiError } from '#lib/api.ts';
	import { isNativeAndroid, nativeAuth } from '#lib/native-auth.svelte.ts';
	import { accounts } from '#lib/stores/accounts.svelte.ts';
	import type { Settings, SettingsUpdate } from '#lib/types.ts';

	import { Button } from '#lib/components/ui/button/index.ts';
	import { Input } from '#lib/components/ui/input/index.ts';
	import { Label } from '#lib/components/ui/label/index.ts';
	import { Skeleton } from '#lib/components/ui/skeleton/index.ts';
	import * as Select from '#lib/components/ui/select/index.ts';
	import BlocklistCard from '#lib/components/app/BlocklistCard.svelte';
	import GmailOAuthCard from '#lib/components/app/GmailOAuthCard.svelte';
	import NotificationsCard from '#lib/components/app/NotificationsCard.svelte';
	import ArrowLeft from '@lucide/svelte/icons/arrow-left';
	import Loader from '@lucide/svelte/icons/loader-circle';
	import RefreshCw from '@lucide/svelte/icons/refresh-cw';

	// Sentinel Select value for "no explicit default → first account".
	const FIRST_SENTINEL = '__first__';

	type Draft = { display_name: string; label: string; short_label: string };

	let loading = $state(true);
	let error = $state<string | null>(null);
	let saving = $state(false);
	let settings = $state<Settings | null>(null);
	let form = $state<Record<string, Draft>>({});
	let defaultFrom = $state<string>(FIRST_SENTINEL);
	let baseline = $state('');

	function snapshot(): string {
		return JSON.stringify({ form, defaultFrom });
	}
	const dirty = $derived(snapshot() !== baseline);

	function hydrate(s: Settings) {
		settings = s;
		const next: Record<string, Draft> = {};
		for (const a of s.accounts) {
			next[a.name] = {
				display_name: a.display_name ?? '',
				label: a.label ?? '',
				short_label: a.short_label ?? ''
			};
		}
		form = next;
		defaultFrom = s.default_from ?? FIRST_SENTINEL;
		baseline = snapshot();
	}

	async function load() {
		loading = true;
		error = null;
		try {
			hydrate(await api.settings());
		} catch (e) {
			error = e instanceof ApiError ? e.detail : 'Failed to load settings';
		} finally {
			loading = false;
		}
	}

	onMount(load);

	const defaultFromLabel = $derived(
		defaultFrom === FIRST_SENTINEL
			? 'First account'
			: (settings?.accounts.find((a) => a.name === defaultFrom)?.label ?? 'First account')
	);

	async function save() {
		if (saving || !dirty || !settings) return;
		saving = true;
		const acctPatch: SettingsUpdate['accounts'] = {};
		for (const a of settings.accounts) {
			const d = form[a.name];
			acctPatch![a.name] = {
				display_name: d.display_name.trim(),
				label: d.label.trim(),
				short_label: d.short_label.trim()
			};
		}
		const body: SettingsUpdate = {
			accounts: acctPatch,
			default_from: defaultFrom === FIRST_SENTINEL ? null : defaultFrom
		};
		try {
			const updated = await api.updateSettings(body);
			accounts.applySettings(updated);
			hydrate(updated);
		} catch (e) {
			toast.error('Settings not saved', {
				description: e instanceof ApiError ? e.detail : 'Please try again.'
			});
		} finally {
			saving = false;
		}
	}

	function goBack() {
		if (typeof history !== 'undefined' && history.length > 1) history.back();
		else void goto('/');
	}
</script>

<svelte:head>
	<title>Settings</title>
</svelte:head>

<div class="mx-auto flex w-full max-w-2xl flex-col">
	<div class="flex items-center gap-2 border-b bg-background px-3 py-2">
		<Button variant="ghost" size="icon" onclick={goBack} aria-label="Back">
			<ArrowLeft class="size-4" />
		</Button>
		<h1 class="min-w-0 flex-1 truncate font-serif text-[19px] font-medium">Settings</h1>
		<Button onclick={save} disabled={!dirty || saving || loading}>
			{#if saving}
				<Loader class="size-4 animate-spin" />
				Saving…
			{:else}
				Save
			{/if}
		</Button>
	</div>

	<div class="flex flex-col gap-4 p-4">
		{#if loading}
			<div class="flex flex-col gap-3 rounded-xl border p-4">
				<Skeleton class="h-4 w-1/3" />
				<Skeleton class="h-9 w-full" />
				<Skeleton class="h-9 w-full" />
			</div>
		{:else if error}
			<div class="flex flex-col items-center gap-3 rounded-lg border border-dashed py-16 text-center">
				<p class="text-sm text-muted-foreground">{error}</p>
				<Button variant="outline" size="sm" onclick={load}>
					<RefreshCw class="size-4" />
					Retry
				</Button>
			</div>
		{:else if settings}
			{#each settings.accounts as acct (acct.name)}
				<div class="flex flex-col gap-3 rounded-xl border bg-card p-4 text-card-foreground shadow-sm">
					<div class="flex flex-col gap-0.5">
						<span class="text-sm font-semibold">{acct.address}</span>
						<span class="text-xs text-muted-foreground">Account “{acct.name}”</span>
					</div>

					<div class="flex flex-col gap-1.5">
						<Label for={`dn-${acct.name}`}>Display name</Label>
						<Input
							id={`dn-${acct.name}`}
							bind:value={form[acct.name].display_name}
							placeholder="No name — emails send as a bare address"
							autocomplete="off"
						/>
					</div>

					<div class="flex flex-col gap-3 sm:flex-row">
						<div class="flex flex-1 flex-col gap-1.5">
							<Label for={`lb-${acct.name}`}>Label</Label>
							<Input
								id={`lb-${acct.name}`}
								bind:value={form[acct.name].label}
								placeholder={acct.name}
								autocomplete="off"
							/>
							<span class="text-xs text-muted-foreground">Shown in the compose from-picker.</span>
						</div>
						<div class="flex flex-1 flex-col gap-1.5">
							<Label for={`sl-${acct.name}`}>Short label</Label>
							<Input
								id={`sl-${acct.name}`}
								bind:value={form[acct.name].short_label}
								placeholder={acct.name}
								autocomplete="off"
							/>
							<span class="text-xs text-muted-foreground">Shown in the account chips.</span>
						</div>
					</div>
				</div>
			{/each}

			<div class="flex flex-col gap-3 rounded-xl border bg-card p-4 text-card-foreground shadow-sm">
				<div class="flex flex-col gap-0.5">
					<span class="text-sm font-semibold">Default send-from account</span>
					<span class="text-xs text-muted-foreground">
						Which account a fresh message starts from. Replies keep matching the
						message they answer.
					</span>
				</div>
				<Select.Root type="single" bind:value={defaultFrom}>
					<Select.Trigger aria-label="Default send-from account" class="w-full">
						<span class="truncate">{defaultFromLabel}</span>
					</Select.Trigger>
					<Select.Content>
						<Select.Item value={FIRST_SENTINEL} label="First account">
							<span class="flex flex-col">
								<span>First account</span>
								<span class="text-xs text-muted-foreground">No explicit default</span>
							</span>
						</Select.Item>
						{#each settings.accounts as acct (acct.name)}
							<Select.Item value={acct.name} label={acct.label}>
								<span class="flex flex-col">
									<span>{acct.label}</span>
									<span class="text-xs text-muted-foreground">{acct.address}</span>
								</span>
							</Select.Item>
						{/each}
					</Select.Content>
				</Select.Root>
			</div>
		{/if}

		<BlocklistCard />
		<GmailOAuthCard />
		<NotificationsCard />

		{#if isNativeAndroid && nativeAuth.isSelfHosted}
			<section
				class="flex items-center justify-between gap-3 rounded-xl border bg-card p-4 text-card-foreground shadow-sm"
				aria-labelledby="android-server-title"
			>
				<div class="min-w-0 flex-1 flex flex-col gap-0.5">
					<span id="android-server-title" class="text-sm font-semibold">Connected server</span>
					<span class="truncate font-mono text-xs text-muted-foreground">
						{nativeAuth.apiOrigin} ({nativeAuth.authMode})
					</span>
				</div>
				<Button variant="outline" size="sm" onclick={() => void nativeAuth.resetServer()}>
					Switch server
				</Button>
			</section>
		{/if}
	</div>
</div>
