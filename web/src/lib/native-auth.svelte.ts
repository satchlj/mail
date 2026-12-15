import { Browser } from '@capacitor/browser';
import { Capacitor, CapacitorCookies, registerPlugin } from '@capacitor/core';

// Self-hosted Android builds prompt for server URL & auth method on first
// launch and save them in Android SecureStorage. Setting VITE_API_BASE_URL
// (with VITE_ANDROID_SELF_HOSTED=0) bakes in a single server instead.
const BAKED_API_ORIGIN = (import.meta.env.VITE_API_BASE_URL ?? '').replace(/\/$/, '');
const SELF_HOSTED_ANDROID =
	import.meta.env.VITE_ANDROID_SELF_HOSTED === '1' ||
	(import.meta.env.VITE_ANDROID_SELF_HOSTED !== '0' && !BAKED_API_ORIGIN);
const DEFAULT_ISSUER = (import.meta.env.VITE_OAUTH_ISSUER ?? '').replace(/\/$/, '');
const DEFAULT_CLIENT_ID = import.meta.env.VITE_OAUTH_CLIENT_ID || 'mail-android';
const DEFAULT_ORIGIN = BAKED_API_ORIGIN;
const SCOPES = 'offline_access authelia.bearer.authz';
const TOKENS_KEY = 'oauth-tokens';
const PENDING_KEY = 'oauth-pending';
const SERVER_CONFIG_KEY = 'server-config';

export type NativeAuthMode = 'oidc' | 'basic' | 'none';

export interface NativeServerConfig {
	apiOrigin: string;
	authMode: NativeAuthMode;
	issuer?: string;
	clientId?: string;
	basicUsername?: string;
	basicPassword?: string;
}

type AuthStatus =
	| 'web'
	| 'checking'
	| 'needs-server'
	| 'signed-out'
	| 'signing-in'
	| 'authenticated'
	| 'error';

interface SecureStoragePlugin {
	set(options: { key: string; value: string }): Promise<void>;
	get(options: { key: string }): Promise<{ value: string | null }>;
	remove(options: { key: string }): Promise<void>;
}

interface Tokens {
	accessToken: string;
	refreshToken: string;
	expiresAt: number;
	/** The grant includes RESOURCE. Refreshing never adds it to an older grant. */
	resource?: string;
}

interface PendingAuthorization {
	state: string;
	verifier: string;
}

class OAuthResponseError extends Error {
	constructor(
		readonly status: number,
		readonly code: string | null,
		message: string
	) {
		super(message);
		this.name = 'OAuthResponseError';
	}
}

/**
 * The session couldn't be refreshed for a reason that may pass (no network, the
 * sign-in server not answering). The saved session stays; the request that
 * needed it fails like any other unreachable-server request.
 */
export class SessionRefreshError extends Error {
	constructor(message = 'Could not reach the sign-in server.') {
		super(message);
		this.name = 'SessionRefreshError';
	}
}

const SecureStorage = registerPlugin<SecureStoragePlugin>('SecureStorage');

export const isNativeAndroid =
	Capacitor.isNativePlatform() && Capacitor.getPlatform() === 'android';

/**
 * The WebView's own fetch, i.e. Chromium's network stack. The Android app
 * makes every request with it rather than through Capacitor's native HTTP
 * plugin: Android's HttpURLConnection tries IPv6 first and waits out the whole
 * connect timeout before trying IPv4, so on a network with broken IPv6 every
 * new connection stalled for seconds. Chromium falls back to IPv4 within
 * 300 ms, reuses one HTTP/2 connection, and copes with network changes.
 * (CapacitorWebFetch is the unpatched fetch if the CapacitorHttp fetch patch is
 * ever turned back on.)
 */
export function webFetch(input: string, init?: RequestInit): Promise<Response> {
	const original = (globalThis as { CapacitorWebFetch?: typeof fetch }).CapacitorWebFetch;
	return (original ?? fetch)(input, init);
}

function asObject(value: unknown): Record<string, unknown> {
	if (typeof value === 'string') {
		try {
			value = JSON.parse(value);
		} catch {
			throw new Error('The sign-in server returned an invalid response.');
		}
	}
	if (!value || typeof value !== 'object') {
		throw new Error('The sign-in server returned an invalid response.');
	}
	return value as Record<string, unknown>;
}

function requiredString(value: unknown, name: string): string {
	if (typeof value !== 'string' || !value) throw new Error(`Sign-in response omitted ${name}.`);
	return value;
}

function base64Url(bytes: Uint8Array): string {
	let binary = '';
	for (const byte of bytes) binary += String.fromCharCode(byte);
	return btoa(binary).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '');
}

function encodeUtf8Base64(text: string): string {
	const bytes = new TextEncoder().encode(text);
	let binary = '';
	for (const byte of bytes) binary += String.fromCharCode(byte);
	return btoa(binary);
}

function randomValue(bytes = 32): string {
	return base64Url(crypto.getRandomValues(new Uint8Array(bytes)));
}

async function pkceChallenge(verifier: string): Promise<string> {
	const digest = await crypto.subtle.digest('SHA-256', new TextEncoder().encode(verifier));
	return base64Url(new Uint8Array(digest));
}

async function readSecret<T>(key: string): Promise<T | null> {
	const { value } = await SecureStorage.get({ key });
	return value ? (JSON.parse(value) as T) : null;
}

async function writeSecret(key: string, value: unknown): Promise<void> {
	await SecureStorage.set({ key, value: JSON.stringify(value) });
}

/** A form POST to the OIDC provider's token/PAR endpoint. */
async function postForm(url: string, values: URLSearchParams): Promise<Record<string, unknown>> {
	const response = await webFetch(url, {
		method: 'POST',
		headers: { 'Content-Type': 'application/x-www-form-urlencoded' },
		body: values.toString(),
		cache: 'no-store',
		signal: AbortSignal.timeout(20_000)
	});
	const body = asObject(await response.text());
	if (response.status < 200 || response.status >= 300) {
		const description = body.error_description ?? body.error;
		throw new OAuthResponseError(
			response.status,
			typeof body.error === 'string' ? body.error : null,
			typeof description === 'string' ? description : `Sign-in failed (${response.status}).`
		);
	}
	return body;
}

interface OidcDiscovery {
	authorizationEndpoint: string;
	tokenEndpoint: string;
	parEndpoint: string | null;
	scopes: string;
}

class NativeAuthState {
	status = $state<AuthStatus>(isNativeAndroid ? 'checking' : 'web');
	message = $state('');
	serverConfig = $state<NativeServerConfig | null>(null);
	private tokens: Tokens | null = null;
	private refreshPromise: Promise<string | null> | null = null;
	private signInPromise: Promise<void> | null = null;
	private discoveryCache = new Map<string, OidcDiscovery>();

	get isSelfHosted(): boolean {
		return SELF_HOSTED_ANDROID;
	}

	get apiOrigin(): string {
		if (this.serverConfig?.apiOrigin) return this.serverConfig.apiOrigin;
		return BAKED_API_ORIGIN;
	}

	get authMode(): NativeAuthMode {
		return this.serverConfig?.authMode ?? 'oidc';
	}

	private get issuer(): string {
		return (this.serverConfig?.issuer || DEFAULT_ISSUER).replace(/\/$/, '');
	}

	private get clientId(): string {
		return this.serverConfig?.clientId || DEFAULT_CLIENT_ID;
	}

	private get oidcOrigin(): string {
		return this.serverConfig?.apiOrigin || DEFAULT_ORIGIN;
	}

	private defaultDiscovery(): OidcDiscovery {
		return {
			authorizationEndpoint: `${this.issuer}/api/oidc/authorization`,
			tokenEndpoint: `${this.issuer}/api/oidc/token`,
			parEndpoint: `${this.issuer}/api/oidc/pushed-authorization-request`,
			scopes: SCOPES
		};
	}

	private async discoverOidc(): Promise<OidcDiscovery> {
		const issuer = this.issuer;
		const cached = this.discoveryCache.get(issuer);
		if (cached) return cached;

		// Preserve zero-extra-roundtrip Authelia defaults for the baked-in issuer.
		if (!this.serverConfig?.issuer && issuer === DEFAULT_ISSUER) {
			const fallback = this.defaultDiscovery();
			this.discoveryCache.set(issuer, fallback);
			return fallback;
		}

		try {
			const res = await webFetch(`${issuer}/.well-known/openid-configuration`, {
				headers: { accept: 'application/json' },
				cache: 'no-store',
				signal: AbortSignal.timeout(10_000)
			});
			if (res.ok) {
				const doc = asObject(await res.text());
				const issuerURL = new URL(issuer);
				const validEndpoint = (raw: unknown): string | null => {
					if (typeof raw !== 'string' || !raw) return null;
					try {
						const u = new URL(raw);
						if (u.protocol === 'https:') return u.toString();
						// Allow http:// only when the issuer itself is http:// on loopback.
						if (
							u.protocol === 'http:' &&
							issuerURL.protocol === 'http:' &&
							u.origin === issuerURL.origin
						) {
							return u.toString();
						}
					} catch {
						// invalid URL
					}
					return null;
				};
				const authz = validEndpoint(doc.authorization_endpoint);
				const token = validEndpoint(doc.token_endpoint);
				if (authz && token) {
					const par = validEndpoint(doc.pushed_authorization_request_endpoint);
					const supported = Array.isArray(doc.scopes_supported)
						? doc.scopes_supported.filter((s): s is string => typeof s === 'string')
						: [];
					const scopes = supported.includes('authelia.bearer.authz')
						? SCOPES
						: 'openid offline_access';
					const discovered: OidcDiscovery = {
						authorizationEndpoint: authz,
						tokenEndpoint: token,
						parEndpoint: par,
						scopes
					};
					this.discoveryCache.set(issuer, discovered);
					return discovered;
				}
			}
		} catch {
			// Fall back to Authelia paths when discovery is unavailable.
		}
		return this.defaultDiscovery();
	}

	private get redirectUri(): string {
		return `${this.oidcOrigin}/android/oauth/callback`;
	}

	private get callbackUri(): string {
		return `${this.oidcOrigin}/android/oauth/complete`;
	}

	private get resource(): string {
		return `${this.oidcOrigin}/`;
	}

	get ready(): boolean {
		return !isNativeAndroid || this.status === 'authenticated';
	}

	/**
	 * Configure and verify a self-hosted server at runtime, persisting it in
	 * Android SecureStorage.
	 */
	async configureServer(cfg: NativeServerConfig): Promise<void> {
		if (!isNativeAndroid) return;
		const parsed = new URL(cfg.apiOrigin.trim());
		if (parsed.protocol !== 'https:' && parsed.protocol !== 'http:') {
			throw new Error('Server URL must start with https:// (or http:// on a private tailnet).');
		}
		const normalized: NativeServerConfig = {
			apiOrigin: parsed.origin + parsed.pathname.replace(/\/$/, ''),
			authMode: cfg.authMode,
			issuer: cfg.issuer?.trim().replace(/\/$/, '') || undefined,
			clientId: cfg.clientId?.trim() || undefined,
			basicUsername: cfg.basicUsername?.trim() || undefined,
			basicPassword: cfg.basicPassword || undefined
		};
		if (normalized.authMode === 'basic' && (!normalized.basicUsername || !normalized.basicPassword)) {
			throw new Error('Username and password are required for Basic Auth.');
		}
		if (normalized.authMode === 'oidc' && !normalized.issuer) {
			throw new Error('OIDC issuer URL is required.');
		}
		// Verify server reachability for Basic/None modes before saving.
		if (normalized.authMode === 'basic' || normalized.authMode === 'none') {
			const headers: Record<string, string> = { accept: 'application/json' };
			if (normalized.authMode === 'basic') {
				const creds = encodeUtf8Base64(`${normalized.basicUsername}:${normalized.basicPassword}`);
				headers.authorization = `Basic ${creds}`;
			}
			const res = await webFetch(`${normalized.apiOrigin}/api/config`, {
				headers,
				redirect: 'manual',
				cache: 'no-store',
				signal: AbortSignal.timeout(15_000)
			});
			if (res.status === 401 || res.status === 403 || res.type === 'opaqueredirect') {
				throw new Error('Server rejected authentication. Check your credentials.');
			}
			if (!res.ok) {
				throw new Error(`Server returned HTTP ${res.status}.`);
			}
		}
		await writeSecret(SERVER_CONFIG_KEY, normalized);
		this.serverConfig = normalized;
		if (normalized.authMode === 'basic' || normalized.authMode === 'none') {
			this.status = 'authenticated';
			this.message = '';
		} else {
			this.status = 'signed-out';
			this.message = '';
		}
	}

	async resetServer(): Promise<void> {
		if (!isNativeAndroid) return;
		await this.clearTokens();
		await SecureStorage.remove({ key: SERVER_CONFIG_KEY });
		this.serverConfig = null;
		this.status = SELF_HOSTED_ANDROID ? 'needs-server' : 'signed-out';
		this.message = '';
	}

	/**
	 * Restore the saved session. Only reads local secure storage: with a saved
	 * session the app opens straight away, and an expired access token is
	 * refreshed in the background (API requests wait for that refresh). The
	 * sign-in screen only appears when there is no usable session.
	 */
	async initialize(): Promise<void> {
		if (!isNativeAndroid) return;
		this.status = 'checking';
		this.message = '';
		if (SELF_HOSTED_ANDROID) {
			try {
				const saved = await readSecret<NativeServerConfig>(SERVER_CONFIG_KEY);
				if (!saved?.apiOrigin) {
					this.status = 'needs-server';
					return;
				}
				this.serverConfig = saved;
				if (saved.authMode === 'basic' || saved.authMode === 'none') {
					this.status = 'authenticated';
					return;
				}
			} catch {
				this.status = 'error';
				this.message = 'Could not unlock your saved server configuration. Tap Retry.';
				return;
			}
		}
		try {
			this.tokens = await readSecret<Tokens>(TOKENS_KEY);
		} catch {
			// Secure storage can occasionally be unavailable while Android is still
			// unlocking it. Keep the encrypted value intact and allow a retry.
			this.status = 'error';
			this.message = 'Could not unlock your saved session. Tap Retry.';
			return;
		}
		if (this.tokens && this.tokens.resource !== this.resource) {
			// Signed in before the grant requested RESOURCE: Authelia rejects its
			// tokens for every API path, so one fresh sign-in is the only way out.
			await this.clearTokens();
			this.status = 'signed-out';
			this.message = 'Sign in again to keep using mail.';
			return;
		}
		if (!this.tokens?.refreshToken) {
			this.status = 'signed-out';
			return;
		}
		this.status = 'authenticated';
		if (this.tokens.accessToken && this.tokens.expiresAt > Date.now() + 60_000) {
			await this.syncCookie(this.tokens);
			return;
		}
		// Refresh in parallel with app startup. If the session ended, the app
		// shows its sign-in screen and waits for the user to open the browser.
		void this.refresh().catch(() => {});
	}

	async signIn(): Promise<void> {
		if (!isNativeAndroid || this.signInPromise) return this.signInPromise ?? Promise.resolve();
		this.signInPromise = this.beginSignIn().finally(() => (this.signInPromise = null));
		return this.signInPromise;
	}

	browserClosed(): void {
		if (this.status !== 'signing-in') return;
		this.status = 'signed-out';
		this.message = 'Sign-in was closed. You can try again when you are ready.';
	}

	private async beginSignIn(): Promise<void> {
		this.status = 'signing-in';
		this.message = 'Opening secure sign-in…';
		try {
			const pending = { state: randomValue(), verifier: randomValue() };
			await writeSecret(PENDING_KEY, pending);
			const oidc = await this.discoverOidc();
			const challenge = await pkceChallenge(pending.verifier);
			const authorization = new URL(oidc.authorizationEndpoint);

			if (oidc.parEndpoint) {
				const pushed = await postForm(
					oidc.parEndpoint,
					new URLSearchParams({
						client_id: this.clientId,
						redirect_uri: this.redirectUri,
						response_type: 'code',
						response_mode: 'form_post',
						scope: oidc.scopes,
						audience: this.resource,
						resource: this.resource,
						state: pending.state,
						code_challenge: challenge,
						code_challenge_method: 'S256'
					})
				);
				const requestUri = requiredString(pushed.request_uri, 'request_uri');
				authorization.searchParams.set('client_id', this.clientId);
				authorization.searchParams.set('request_uri', requestUri);
			} else {
				authorization.searchParams.set('client_id', this.clientId);
				authorization.searchParams.set('redirect_uri', this.redirectUri);
				authorization.searchParams.set('response_type', 'code');
				authorization.searchParams.set('response_mode', 'form_post');
				authorization.searchParams.set('scope', oidc.scopes);
				authorization.searchParams.set('resource', this.resource);
				authorization.searchParams.set('state', pending.state);
				authorization.searchParams.set('code_challenge', challenge);
				authorization.searchParams.set('code_challenge_method', 'S256');
			}
			await Browser.open({ url: authorization.toString(), toolbarColor: '#0a0a0a' });
			this.message = 'Finish signing in, then return here.';
		} catch (error) {
			this.status = 'error';
			this.message = error instanceof Error ? error.message : 'Could not start sign-in.';
		}
	}

	async handleCallback(value: string): Promise<boolean> {
		if (!isNativeAndroid) return false;
		let url: URL;
		try {
			url = new URL(value);
		} catch {
			return false;
		}
		if (`${url.origin}${url.pathname}` !== this.callbackUri) return false;

		this.status = 'checking';
		this.message = 'Completing sign-in…';
		try {
			const oauthError = url.searchParams.get('error');
			if (oauthError) {
				throw new Error(url.searchParams.get('error_description') || oauthError);
			}
			const code = url.searchParams.get('code');
			const state = url.searchParams.get('state');
			const pending = await readSecret<PendingAuthorization>(PENDING_KEY);
			if (!code || !state || !pending || state !== pending.state) {
				throw new Error('The sign-in response could not be verified. Please try again.');
			}

			const oidc = await this.discoverOidc();
			const body = await postForm(
				oidc.tokenEndpoint,
				new URLSearchParams({
					grant_type: 'authorization_code',
					client_id: this.clientId,
					redirect_uri: this.redirectUri,
					code,
					code_verifier: pending.verifier
				})
			);
			await this.acceptTokens(body, null);
			await SecureStorage.remove({ key: PENDING_KEY });
			this.status = 'authenticated';
			this.message = '';
			try {
				await Browser.close();
			} catch {
				// The Android Custom Tab may already have closed on the App Link.
			}
		} catch (error) {
			this.status = 'error';
			this.message = error instanceof Error ? error.message : 'Could not complete sign-in.';
		}
		return true;
	}

	/**
	 * A current access token, refreshing first if needed. Null means signed out;
	 * throws SessionRefreshError when the sign-in server can't be reached.
	 */
	async getAccessToken(): Promise<string | null> {
		if (!isNativeAndroid) return null;
		if (this.tokens?.accessToken && this.tokens.expiresAt > Date.now() + 60_000) {
			return this.tokens.accessToken;
		}
		return this.refresh();
	}

	/**
	 * The proxy still redirected a freshly refreshed token to the login portal,
	 * so the grant itself no longer authorizes the API. Drop it and show the sign-in screen.
	 */
	async rejectGrant(): Promise<void> {
		if (!isNativeAndroid || !this.tokens) return;
		await this.clearTokens();
		this.status = 'signed-out';
		this.message = 'Your session was not accepted. Sign in again.';
	}

	/**
	 * Refresh even if the cached access token has not reached its local expiry.
	 * Same results as getAccessToken.
	 */
	async forceRefresh(): Promise<string | null> {
		if (!isNativeAndroid) return null;
		return this.refresh();
	}

	private async refresh(): Promise<string | null> {
		if (this.refreshPromise) return this.refreshPromise;
		this.refreshPromise = this.performRefresh().finally(() => (this.refreshPromise = null));
		return this.refreshPromise;
	}

	private async performRefresh(): Promise<string | null> {
		const refreshToken = this.tokens?.refreshToken;
		if (!refreshToken) return null;
		try {
			const oidc = await this.discoverOidc();
			const body = await postForm(
				oidc.tokenEndpoint,
				new URLSearchParams({
					grant_type: 'refresh_token',
					client_id: this.clientId,
					refresh_token: refreshToken
				})
			);
			await this.acceptTokens(body, refreshToken);
			this.status = 'authenticated';
			return this.tokens?.accessToken ?? null;
		} catch (error) {
			// OAuth invalid_grant is the authoritative signal that the durable
			// session really ended. Timeouts, offline starts and 5xx responses must
			// never erase a valid refresh token or launch Authelia again.
			if (
				error instanceof OAuthResponseError &&
				(error.code === 'invalid_grant' || error.code === 'invalid_client')
			) {
				await this.clearTokens();
				this.status = 'signed-out';
				this.message = 'Your saved session expired. Sign in again.';
				return null;
			}
			// The app stays open; the requests waiting on this token report the
			// server as unreachable and retry on their own schedule.
			throw new SessionRefreshError();
		}
	}

	private async acceptTokens(body: Record<string, unknown>, previousRefresh: string | null): Promise<void> {
		const accessToken = requiredString(body.access_token, 'access_token');
		const refreshToken =
			typeof body.refresh_token === 'string' && body.refresh_token
				? body.refresh_token
				: previousRefresh;
		if (!refreshToken) throw new Error('Sign-in did not grant offline access.');
		const parsedExpiry =
			typeof body.expires_in === 'number' ? body.expires_in : Number(body.expires_in);
		const expiresIn = Number.isFinite(parsedExpiry) ? parsedExpiry : 3600;
		this.tokens = {
			accessToken,
			refreshToken,
			expiresAt: Date.now() + Math.max(60, expiresIn) * 1000,
			resource: previousRefresh ? this.tokens?.resource : this.resource
		};
		await writeSecret(TOKENS_KEY, this.tokens);
		await this.syncCookie(this.tokens);
	}

	private async syncCookie(tokens: Tokens): Promise<void> {
		const origin = this.apiOrigin;
		if (!origin) return;
		try {
			await CapacitorCookies.setCookie({
				url: origin,
				key: 'unified_mail_bearer',
				value: tokens.accessToken,
				path: '/',
				expires: new Date(tokens.expiresAt).toISOString()
			});
		} catch (error) {
			// API calls authenticate with the Authorization header. This cookie is a
			// compatibility aid for WebView resources and must not invalidate login.
			console.warn('could not synchronize native bearer cookie', error);
		}
	}

	private async clearTokens(): Promise<void> {
		this.tokens = null;
		await SecureStorage.remove({ key: TOKENS_KEY });
		const origin = this.apiOrigin;
		if (origin) {
			try {
				await CapacitorCookies.deleteCookie({
					url: origin,
					key: 'unified_mail_bearer'
				});
			} catch {
				// Secure storage is authoritative; a stale compatibility cookie cannot
				// authenticate API requests after the in-memory token is cleared.
			}
		}
	}
}

export const nativeAuth = new NativeAuthState();

export function getNativeApiOrigin(): string {
	return nativeAuth.apiOrigin;
}

export async function getNativeAuthHeader(forceRefresh = false): Promise<string | null> {
	if (!isNativeAndroid) return null;
	if (nativeAuth.authMode === 'none') return '';
	if (nativeAuth.authMode === 'basic') {
		const u = nativeAuth.serverConfig?.basicUsername ?? '';
		const p = nativeAuth.serverConfig?.basicPassword ?? '';
		if (!u || !p) return null;
		return `Basic ${encodeUtf8Base64(`${u}:${p}`)}`;
	}
	const token = forceRefresh
		? await nativeAuth.forceRefresh()
		: await nativeAuth.getAccessToken();
	return token ? `Bearer ${token}` : null;
}

export async function getNativeAccessToken(): Promise<string | null> {
	return nativeAuth.getAccessToken();
}

export async function refreshNativeAccessToken(): Promise<string | null> {
	return nativeAuth.forceRefresh();
}

export async function rejectNativeGrant(): Promise<void> {
	return nativeAuth.rejectGrant();
}
