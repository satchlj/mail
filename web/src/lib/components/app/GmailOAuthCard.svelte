<script lang="ts">
	import { onMount } from 'svelte';
	import { Browser } from '@capacitor/browser';
	import { toast } from '#lib/toast.ts';
	import { api, ApiError } from '#lib/api.ts';
	import { isNativeAndroid } from '#lib/native-auth.svelte.ts';
	import type { GmailOAuthStatus } from '#lib/types.ts';

	import { Button } from '#lib/components/ui/button/index.ts';
	import Loader from '@lucide/svelte/icons/loader-circle';

	let gmailOAuth = $state<GmailOAuthStatus | null>(null);
	let gmailStarting = $state<string | null>(null);
	let clientJsonText = $state('');
	let uploadingClient = $state(false);
	let showClientForm = $state(false);

	async function loadGmailOAuth() {
		try {
			gmailOAuth = await api.gmailOAuthStatus();
		} catch {
			// Older server without browser OAuth routes; hide card cleanly.
			gmailOAuth = null;
		}
	}

	async function startGmailSignIn(accountName: string) {
		if (gmailStarting) return;
		gmailStarting = accountName;
		try {
			const { authorize_url } = await api.startGmailOAuth(accountName);
			if (isNativeAndroid) {
				// Google blocks OAuth inside embedded WebViews; open in a Custom Tab.
				await Browser.open({ url: authorize_url, toolbarColor: '#0a0a0a' });
				gmailStarting = null;
				return;
			}
			window.location.assign(authorize_url);
		} catch (e) {
			toast.error('Could not start Google sign-in', {
				description: e instanceof ApiError ? e.detail : 'Please try again.'
			});
			gmailStarting = null;
		}
	}

	async function saveClientJson(e: SubmitEvent) {
		e.preventDefault();
		if (!clientJsonText.trim() || uploadingClient) return;
		uploadingClient = true;
		try {
			gmailOAuth = await api.uploadGmailOAuthClient(clientJsonText.trim());
			clientJsonText = '';
			showClientForm = false;
			toast.success('Google OAuth client saved');
		} catch (err) {
			toast.error('Invalid OAuth client JSON', {
				description: err instanceof ApiError ? err.detail : 'Check the downloaded Google JSON.'
			});
		} finally {
			uploadingClient = false;
		}
	}

	async function copyRedirectUri(uri: string) {
		try {
			await navigator.clipboard.writeText(uri);
			toast.success('Redirect URI copied');
		} catch {
			toast.error('Could not copy to clipboard');
		}
	}

	onMount(() => {
		void loadGmailOAuth();
		if (typeof window !== 'undefined') {
			const params = new URLSearchParams(window.location.search);
			const result = params.get('gmail_oauth');
			if (result) {
				const acct = params.get('account') || 'Gmail';
				const detail = params.get('detail') || '';
				if (result === 'ok') {
					toast.success(`${acct} signed in`, {
						description: 'Sync has been queued for this account.'
					});
				} else {
					toast.error(`${acct} sign-in failed`, {
						description: detail || 'Google did not complete authorization.'
					});
				}
				params.delete('gmail_oauth');
				params.delete('account');
				params.delete('detail');
				const next = params.toString();
				window.history.replaceState(null, '', window.location.pathname + (next ? `?${next}` : ''));
			}
		}
	});
</script>

{#if gmailOAuth && gmailOAuth.accounts.length > 0}
	<section
		class="flex flex-col gap-3 rounded-xl border bg-card p-4 text-card-foreground shadow-sm"
		aria-labelledby="gmail-oauth-title"
	>
		<div class="flex items-start justify-between gap-2">
			<div class="flex flex-col gap-0.5">
				<span id="gmail-oauth-title" class="text-sm font-semibold">Gmail sign-in</span>
				<span class="text-xs text-muted-foreground">
					Authorize Gmail accounts directly in the browser without running <span class="font-mono">gmi auth</span> on the server.
				</span>
			</div>
			<Button variant="ghost" size="sm" onclick={() => (showClientForm = !showClientForm)}>
				{gmailOAuth.client_configured ? 'Update client JSON' : 'Set up client JSON'}
			</Button>
		</div>

		{#if !gmailOAuth.client_configured || showClientForm}
			<div class="flex flex-col gap-2 rounded-lg border bg-muted/40 p-3 text-xs">
				<p class="text-muted-foreground">
					Create a <strong>Web application</strong> OAuth client in Google Cloud Console with this
					Authorized Redirect URI, then paste its JSON below:
				</p>
				{#if gmailOAuth.redirect_uri}
					<div class="flex items-center gap-2">
						<code class="min-w-0 flex-1 truncate rounded bg-background px-2 py-1 font-mono text-[11px]">
							{gmailOAuth.redirect_uri}
						</code>
						<Button
							type="button"
							variant="outline"
							size="sm"
							onclick={() => copyRedirectUri(gmailOAuth!.redirect_uri)}
						>
							Copy
						</Button>
					</div>
				{:else}
					<p class="text-amber-600 dark:text-amber-400">
						Set <span class="font-mono">public_origin</span> in your server config to enable browser Gmail sign-in.
					</p>
				{/if}
				<form class="flex flex-col gap-2" onsubmit={saveClientJson}>
					<textarea
						bind:value={clientJsonText}
						rows="4"
						placeholder={'{"web":{"client_id":"...","client_secret":"..."}}'}
						class="w-full rounded-md border bg-background px-2.5 py-2 font-mono text-xs outline-none focus-visible:ring-2 focus-visible:ring-ring"
					></textarea>
					<div class="flex justify-end">
						<Button type="submit" size="sm" disabled={!clientJsonText.trim() || uploadingClient}>
							{#if uploadingClient}
								<Loader class="size-4 animate-spin" />
							{/if}
							Save client JSON
						</Button>
					</div>
				</form>
			</div>
		{:else if gmailOAuth.client_type === 'installed'}
			<p class="text-xs text-amber-600 dark:text-amber-400">
				The configured client JSON is a Desktop ("installed") client. Browser sign-in requires a
				<strong>Web application</strong> OAuth client with redirect URI
				<span class="font-mono">{gmailOAuth.redirect_uri}</span>.
			</p>
		{/if}

		<ul class="flex flex-col gap-2">
			{#each gmailOAuth.accounts as acct (acct.name)}
				<li class="flex items-center justify-between gap-3 rounded-lg border px-3 py-2">
					<div class="min-w-0 flex-1">
						<div class="truncate text-sm font-medium">{acct.address || acct.label}</div>
						<div class="text-xs text-muted-foreground">
							{#if acct.connected && acct.has_refresh_token}
								Connected
							{:else if acct.connected}
								Connected (no refresh token — re-authorize)
							{:else}
								Not signed in
							{/if}
						</div>
					</div>
					<Button
						variant={acct.connected && acct.has_refresh_token ? 'outline' : 'default'}
						size="sm"
						disabled={!gmailOAuth.client_configured || !gmailOAuth.redirect_uri || gmailStarting !== null}
						onclick={() => startGmailSignIn(acct.name)}
					>
						{#if gmailStarting === acct.name}
							<Loader class="size-4 animate-spin" />
						{/if}
						{acct.connected ? 'Re-authorize' : 'Sign in with Google'}
					</Button>
				</li>
			{/each}
		</ul>
	</section>
{/if}
