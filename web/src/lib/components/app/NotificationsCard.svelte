<script lang="ts">
	import { onMount } from 'svelte';
	import { toast } from '#lib/toast.ts';
	import { api, ApiError } from '#lib/api.ts';
	import { isNativeAndroid } from '#lib/native-auth.svelte.ts';

	import { Button } from '#lib/components/ui/button/index.ts';
	import Loader from '@lucide/svelte/icons/loader-circle';

	let webPushSupported = $state(false);
	let webPushEnabled = $state(false);
	let webPushDenied = $state(false);
	let webPushBusy = $state(false);

	function urlBase64ToUint8Array(base64String: string): Uint8Array {
		const padding = '='.repeat((4 - (base64String.length % 4)) % 4);
		const base64 = (base64String + padding).replace(/-/g, '+').replace(/_/g, '/');
		const raw = atob(base64);
		const out = new Uint8Array(raw.length);
		for (let i = 0; i < raw.length; i++) out[i] = raw.charCodeAt(i);
		return out;
	}

	async function checkWebPush() {
		if (
			isNativeAndroid ||
			typeof window === 'undefined' ||
			!('serviceWorker' in navigator) ||
			!('PushManager' in window) ||
			typeof Notification === 'undefined'
		) {
			webPushSupported = false;
			return;
		}
		webPushSupported = true;
		webPushDenied = Notification.permission === 'denied';
		try {
			const reg = await navigator.serviceWorker.ready;
			const sub = await reg.pushManager.getSubscription();
			webPushEnabled = !!sub;
		} catch {
			webPushEnabled = false;
		}
	}

	async function enableWebPush() {
		if (webPushBusy) return;
		webPushBusy = true;
		try {
			const perm = await Notification.requestPermission();
			webPushDenied = perm === 'denied';
			if (perm !== 'granted') {
				toast.error('Notifications not granted', {
					description: 'Allow notifications in your browser site settings to enable push.'
				});
				return;
			}
			const { public_key } = await api.webPushVapidKey();
			const reg = await navigator.serviceWorker.ready;
			const keyBytes = urlBase64ToUint8Array(public_key);
			const sub = await reg.pushManager.subscribe({
				userVisibleOnly: true,
				applicationServerKey: keyBytes.buffer as ArrayBuffer
			});
			const json = sub.toJSON();
			if (!json.endpoint || !json.keys?.p256dh || !json.keys?.auth) {
				throw new Error('Browser returned an incomplete push subscription.');
			}
			await api.registerWebPush({
				endpoint: json.endpoint,
				keys: { p256dh: json.keys.p256dh, auth: json.keys.auth }
			});
			webPushEnabled = true;
			toast.success('Browser notifications enabled');
		} catch (e) {
			toast.error('Could not enable notifications', {
				description:
					e instanceof ApiError
						? e.detail
						: e instanceof Error
							? e.message
							: 'Please try again.'
			});
		} finally {
			webPushBusy = false;
		}
	}

	async function disableWebPush() {
		if (webPushBusy) return;
		webPushBusy = true;
		try {
			const reg = await navigator.serviceWorker.ready;
			const sub = await reg.pushManager.getSubscription();
			if (sub) {
				const endpoint = sub.endpoint;
				await sub.unsubscribe();
				await api.unregisterWebPush(endpoint).catch(() => {});
			}
			webPushEnabled = false;
			toast.success('Browser notifications disabled');
		} catch (e) {
			toast.error('Could not disable notifications', {
				description: e instanceof Error ? e.message : 'Please try again.'
			});
		} finally {
			webPushBusy = false;
		}
	}

	onMount(() => {
		void checkWebPush();
	});
</script>

{#if webPushSupported}
	<section
		class="flex items-center justify-between gap-3 rounded-xl border bg-card p-4 text-card-foreground shadow-sm"
		aria-labelledby="web-push-title"
	>
		<div class="flex flex-col gap-0.5">
			<span id="web-push-title" class="text-sm font-semibold">Browser notifications</span>
			<span class="text-xs text-muted-foreground">
				{#if webPushDenied}
					Blocked in browser site settings. Re-allow notifications for this site to enable push.
				{:else if webPushEnabled}
					Enabled on this browser via encrypted Web Push (VAPID).
				{:else}
					Receive new-mail alerts directly from your server in this browser or Home Screen PWA.
				{/if}
			</span>
		</div>
		{#if webPushEnabled}
			<Button variant="outline" size="sm" disabled={webPushBusy} onclick={disableWebPush}>
				{#if webPushBusy}
					<Loader class="size-4 animate-spin" />
				{/if}
				Disable
			</Button>
		{:else}
			<Button size="sm" disabled={webPushBusy || webPushDenied} onclick={enableWebPush}>
				{#if webPushBusy}
					<Loader class="size-4 animate-spin" />
				{/if}
				Enable
			</Button>
		{/if}
	</section>
{/if}
