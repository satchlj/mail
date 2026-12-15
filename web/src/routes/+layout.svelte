<script lang="ts">
	import '../app.css';
	import { onMount, tick } from 'svelte';
	import { afterNavigate } from '$app/navigation';
	import { page } from '$app/state';
	import { ModeWatcher, mode } from 'mode-watcher';
	import { Toaster } from '#lib/components/ui/sonner/index.ts';
	import * as Tooltip from '#lib/components/ui/tooltip/index.ts';
	import * as Sheet from '#lib/components/ui/sheet/index.ts';

	import { accounts } from '#lib/stores/accounts.svelte.ts';
	import { mail } from '#lib/stores/mail.svelte.ts';
	import { ui } from '#lib/stores/ui.svelte.ts';
	import { handleKeydown } from '#lib/keyboard.ts';
	import {
		resetNativePushRegistration,
		startNativeBridge,
		syncNativePushRegistration
	} from '#lib/native.ts';
	import { isNativeAndroid, nativeAuth, type NativeAuthMode } from '#lib/native-auth.svelte.ts';

	let serverUrlInput = $state('');
	let serverAuthMode = $state<NativeAuthMode>('basic');
	let serverUsername = $state('');
	let serverPassword = $state('');
	let serverIssuer = $state('');
	let serverClientId = $state('unified-mail-android');
	let serverError = $state('');
	let serverConnecting = $state(false);

	async function connectServer(e: SubmitEvent) {
		e.preventDefault();
		if (serverConnecting) return;
		serverConnecting = true;
		serverError = '';
		try {
			await nativeAuth.configureServer({
				apiOrigin: serverUrlInput,
				authMode: serverAuthMode,
				basicUsername: serverUsername,
				basicPassword: serverPassword,
				issuer: serverIssuer,
				clientId: serverClientId
			});
		} catch (err) {
			serverError = err instanceof Error ? err.message : 'Could not connect to server.';
		} finally {
			serverConnecting = false;
		}
	}

	import Header from '#lib/components/app/Header.svelte';
	import Sidebar from '#lib/components/app/Sidebar.svelte';
	import KeyboardHelp from '#lib/components/app/KeyboardHelp.svelte';
	import ThemeToggle from '#lib/components/app/ThemeToggle.svelte';

	let { children } = $props();

	let mounted = $state(false);
	let activeOrigin: string | null = null;
	let mailStarted = false;

	// Background polling lifecycle (revision 15s, health 30s). Presets load once.
	// The PWA starts immediately; Android waits until its bearer session is ready.
	onMount(() => {
		mounted = true;
		let stopNative: (() => void) | undefined;
		void startNativeBridge().then((stop) => {
			if (mounted) stopNative = stop;
			else stop();
		});
		return () => {
			mounted = false;
			stopNative?.();
			if (mailStarted) {
				mail.stop();
				mailStarted = false;
			}
		};
	});

	$effect(() => {
		if (!mounted) return;
		const ready = nativeAuth.ready;
		const origin = nativeAuth.apiOrigin;
		if (!ready) {
			if (mailStarted) {
				mail.reset();
				accounts.reset();
				resetNativePushRegistration();
				mailStarted = false;
				activeOrigin = null;
			}
			return;
		}
		if (mailStarted && activeOrigin !== origin) {
			mail.reset();
			accounts.reset();
			resetNativePushRegistration();
			mailStarted = false;
		}
		if (!mailStarted) {
			mailStarted = true;
			activeOrigin = origin;
			mail.start();
			void syncNativePushRegistration();
		}
	});

	// URL is the single source of truth for list state; reload when it changes.
	// Android must not resolve that URL until encrypted session restoration has
	// finished: an early request has no bearer token and briefly surfaces the
	// expected 401 as a mail-loading error during cold start.
	$effect(() => {
		if (!nativeAuth.ready) return;
		mail.syncFromUrl();
	});

	// The MAIN column is the scroll container (not the window). SvelteKit's
	// scroll restoration only manages the window, so we reset the container to
	// the top on every navigation. Without this, opening a thread from a
	// scrolled list would start mid-page.
	let mainEl = $state<HTMLElement | null>(null);
	afterNavigate(async () => {
		await tick();
		mainEl?.scrollTo(0, 0);
	});

	// On a thread route the thread page renders its own sticky topbar (back /
	// archive / star / overflow) below md. Hiding the global inbox Header there
	// (mobile only) lets the thread topbar own the very top of the screen.
	// Desktop keeps the global Header on every route, unchanged.
	const isThreadRoute = $derived(page.url.pathname.startsWith('/thread/'));

	// Theme is toggle-based (mode-watcher writes the `.dark` class + localStorage),
	// so the static media-query <meta name="theme-color"> tags in app.html track
	// the OS scheme, not the in-app toggle. Keep the PWA status-bar color in sync
	// with the *resolved* app theme by pointing an override meta at the matching
	// token bg (#ffffff light / #0a0a0a dark). Runs in the browser only.
	$effect(() => {
		const resolved = mode.current; // 'light' | 'dark' | undefined (pre-hydrate)
		if (!resolved || typeof document === 'undefined') return;
		let tag = document.querySelector<HTMLMetaElement>('meta[name="theme-color"][data-app-theme]');
		if (!tag) {
			tag = document.createElement('meta');
			tag.setAttribute('name', 'theme-color');
			tag.setAttribute('data-app-theme', '');
			document.head.appendChild(tag);
		}
		tag.setAttribute('content', resolved === 'dark' ? '#0a0a0a' : '#ffffff');
	});
</script>

<svelte:window onkeydown={handleKeydown} />

<ModeWatcher />
<!-- Success feedback stays out of the mobile action area and uses the compact,
     neutral treatment in app.css. Rich colors remain enabled so warnings and
     errors retain their higher-visibility semantic styling. -->
<!-- Bottom of the screen, clear of the search bar and top actions: sonner
     centres every toast below 600px, so bottom-left only applies on wide screens. -->
<Toaster
	richColors
	position="bottom-left"
	visibleToasts={2}
	mobileOffset={{ bottom: 'calc(env(safe-area-inset-bottom, 0px) + 76px)' }}
/>
<KeyboardHelp />

<!-- Tooltip.Provider must wrap the Sheet too: the drawer renders Sidebar,
     whose tooltips throw "Context Tooltip.Provider not found" (and kill the
     drawer) if mounted outside the provider. -->
<Tooltip.Provider delayDuration={300}>
{#if isNativeAndroid && !nativeAuth.ready}
	<div class="flex h-svh items-center justify-center bg-background px-8 text-foreground">
		<div class="flex max-w-sm flex-col items-center text-center">
			<img src="/icons/icon-192.png?v=correspondence-1" class="mb-5 size-16" alt="" />
			<h1 class="text-xl font-semibold">Mail</h1>
			<!-- Restoring a saved session takes a moment, so it shows no text: a
			     sentence flashing past on every open reads as a hang. -->
			<p class="mt-2 min-h-6 text-sm leading-6 text-muted-foreground">
				{nativeAuth.message}
			</p>
			{#if nativeAuth.status === 'needs-server'}
				<form class="mt-4 flex w-full flex-col gap-3 text-left" onsubmit={connectServer}>
					<label class="flex flex-col gap-1 text-xs font-medium">
						Server URL
						<input
							type="url"
							required
							bind:value={serverUrlInput}
							placeholder="https://mail.example.com"
							class="h-10 rounded-lg border bg-background px-3 text-sm outline-none focus-visible:ring-2 focus-visible:ring-ring"
						/>
					</label>
					<label class="flex flex-col gap-1 text-xs font-medium">
						Authentication
						<select
							bind:value={serverAuthMode}
							class="h-10 rounded-lg border bg-background px-3 text-sm outline-none focus-visible:ring-2 focus-visible:ring-ring"
						>
							<option value="basic">HTTP Basic Auth (Caddy / nginx)</option>
							<option value="none">None (Tailscale / private VPN)</option>
							<option value="oidc">OIDC / Authelia (passkey)</option>
						</select>
					</label>
					{#if serverAuthMode === 'basic'}
						<label class="flex flex-col gap-1 text-xs font-medium">
							Username
							<input
								type="text"
								required
								bind:value={serverUsername}
								autocomplete="username"
								class="h-10 rounded-lg border bg-background px-3 text-sm outline-none focus-visible:ring-2 focus-visible:ring-ring"
							/>
						</label>
						<label class="flex flex-col gap-1 text-xs font-medium">
							Password
							<input
								type="password"
								required
								bind:value={serverPassword}
								autocomplete="current-password"
								class="h-10 rounded-lg border bg-background px-3 text-sm outline-none focus-visible:ring-2 focus-visible:ring-ring"
							/>
						</label>
					{:else if serverAuthMode === 'oidc'}
						<label class="flex flex-col gap-1 text-xs font-medium">
							OIDC issuer URL
							<input
								type="url"
								required
								bind:value={serverIssuer}
								placeholder="https://auth.example.com"
								class="h-10 rounded-lg border bg-background px-3 text-sm outline-none focus-visible:ring-2 focus-visible:ring-ring"
							/>
						</label>
						<label class="flex flex-col gap-1 text-xs font-medium">
							Client ID
							<input
								type="text"
								bind:value={serverClientId}
								class="h-10 rounded-lg border bg-background px-3 text-sm outline-none focus-visible:ring-2 focus-visible:ring-ring"
							/>
						</label>
					{/if}
					{#if serverError}
						<p class="text-xs text-destructive">{serverError}</p>
					{/if}
					<button
						type="submit"
						disabled={serverConnecting}
						class="mt-1 min-h-11 rounded-full bg-primary px-7 text-sm font-medium text-primary-foreground active:scale-[0.98] disabled:opacity-60"
					>
						{serverConnecting ? 'Connecting…' : 'Connect'}
					</button>
				</form>
			{:else if nativeAuth.status === 'signed-out'}
				<button
					type="button"
					class="mt-6 min-h-12 rounded-full bg-primary px-7 text-sm font-medium text-primary-foreground active:scale-[0.98]"
					onclick={() => void nativeAuth.signIn()}
				>
					Sign in with passkey
				</button>
				{#if nativeAuth.isSelfHosted}
					<button
						type="button"
						class="mt-3 text-xs text-muted-foreground underline"
						onclick={() => void nativeAuth.resetServer()}
					>
						Change server
					</button>
				{/if}
			{:else if nativeAuth.status === 'error'}
				<button
					type="button"
					class="mt-6 min-h-12 rounded-full bg-primary px-7 text-sm font-medium text-primary-foreground active:scale-[0.98]"
					onclick={() => void nativeAuth.initialize()}
				>
					Retry
				</button>
			{/if}
		</div>
	</div>
{:else}
<!-- Mobile sidebar Sheet: same content as the desktop rail. -->
<Sheet.Root bind:open={ui.sidebarOpen}>
	<Sheet.Content side="left" class="w-[280px] p-0">
		<Sheet.Header class="flex-row items-center border-b px-3 py-3">
			<Sheet.Title class="flex flex-1 items-center gap-2 text-base">
				<img src="/favicon.svg?v=correspondence-1" class="size-5" alt="" />
				Mail
			</Sheet.Title>
			<!-- mr-9 clears Sheet.Content's built-in absolute close X (top-4 right-4),
			     which otherwise sits exactly on top of this toggle; mt-1 drops it
			     4px to sit on the same baseline as that X (header py-3 vs top-4).
			     tooltip={false}: the Sheet autofocuses this control on open, and a
			     focused tooltip trigger pops its tooltip — annoying by default. -->
			<ThemeToggle class="mt-1 mr-9" tooltip={false} />
		</Sheet.Header>
		<Sidebar mobile onNavigate={() => (ui.sidebarOpen = false)} />
	</Sheet.Content>
</Sheet.Root>

	<!-- Viewport-fixed app shell: the whole shell fills the viewport and never
	     scrolls at the window level, so the desktop rail stays put. -->
	<div class="flex h-svh overflow-hidden">
		<!-- Desktop rail (fixed 236px, no brand header per Iteration v2). Full
		     height, does NOT move; its own content scrolls internally. -->
		<aside
			class="hidden shrink-0 flex-col border-r bg-sidebar md:flex"
			style="width: 236px"
		>
			<div class="min-h-0 flex-1 overflow-y-auto">
				<Sidebar />
			</div>
		</aside>

		<!-- Main column: Header pinned at top, MAIN below it is the scroll
		     container for page content. -->
		<div class="flex min-w-0 flex-1 flex-col">
			<!-- On thread routes the global Header is hidden below md so the thread's
			     own sticky topbar sits at the very top; it stays on desktop (md:block)
			     and on every non-thread route it renders at all sizes. -->
			<div class={isThreadRoute ? 'hidden md:block' : 'contents'}>
				<Header />
			</div>
			<main bind:this={mainEl} class="min-h-0 flex-1 overflow-y-auto">
				{@render children()}
			</main>
		</div>
	</div>
{/if}
</Tooltip.Provider>
