// Typed API client for the unified-mail server. The PWA uses same-origin /api
// (dev proxies it to 127.0.0.1:8377); the Android bundle compiles in the HTTPS
// server origin because its UI is served from Capacitor's local WebView origin.
//
// Every non-2xx response throws ApiError with a human-readable `.detail`
// (FastAPI puts the useful message in `{detail: ...}`; notmuch parse errors
// come back as 400s with the parser message in there).

import type {
	Blocklist,
	BlocklistAddResult,
	GmailOAuthStatus,
	Health,
	InstanceConfig,
	Message,
	QueryPresets,
	Revision,
	Settings,
	SettingsUpdate,
	SyncResult,
	Thread,
	ThreadSummary,
	UnsubscribeResult,
	WebPushSubscriptionPayload
} from './types';
import {
	getNativeApiOrigin,
	getNativeAuthHeader,
	isNativeAndroid,
	nativeAuth,
	rejectNativeGrant,
	SessionRefreshError,
	webFetch
} from './native-auth.svelte';
import {
	connection,
	connectionMessage,
	frontDoorCode,
	problemForStatus,
	problemForThrown,
	type ConnectionProblemKind
} from './stores/connection.svelte';

export { openRevisionStream, type RevisionStreamHandlers } from './api/sse';

function apiUrl(path: string): string {
	return `${getNativeApiOrigin()}/api${path}`;
}

/** Origin against which sanitized email-body /api URLs should resolve. */
export function apiOrigin(): string {
	return getNativeApiOrigin() || (typeof location !== 'undefined' ? location.origin : '');
}

/**
 * Response of /api/archive and /api/trash: `ok` plus one boolean per configured
 * account (keyed by account name) reporting whether that account changed. The
 * account keys are instance data, so the map is open.
 */
export type MutationResult = { ok: boolean } & Record<string, boolean>;

/** Response of /api/snooze: a MutationResult plus the accepted wake-up time. */
export type SnoozeResult = { ok: boolean; until: number } & Record<string, boolean | number>;

/** A single address suggestion from the contacts autocomplete. */
export interface ContactSuggestion {
	name: string;
	email: string;
	source: 'contact' | 'history';
}

/** Two ranked layers: saved contacts first, then mail-history addresses. */
export interface ContactSuggestions {
	contacts: ContactSuggestion[];
	history: ContactSuggestion[];
}

/** Contacts subsystem status. `authorized` is false until macOS grants access. */
export interface ContactsStatus {
	available: boolean;
	authorized: boolean;
	saved_count: number;
	history_count: number;
}

export class ApiError extends Error {
	status: number;
	detail: string;
	/** Set when the request never reached the API; detail then explains why. */
	connection: ConnectionProblemKind | null;

	constructor(status: number, detail: string, connection: ConnectionProblemKind | null = null) {
		const message = connection ? connectionMessage(connection) : detail;
		super(message);
		this.name = 'ApiError';
		this.status = status;
		this.detail = message;
		this.connection = connection;
	}
}

/**
 * True once an expired-session reload has been kicked off, so a burst of
 * concurrent polls doesn't queue up multiple reloads.
 */
let reloadingForAuth = false;

/**
 * The reverse proxy answers every request with a 302 to the Authelia portal
 * once the session cookie expires. Following that redirect from fetch() just
 * yields an opaque cross-origin failure that used to surface as bogus toasts
 * ("Sync failed") — so browser requests use redirect:'manual', and a redirect
 * answer means "signed out": reload the page, which re-enters the login flow
 * and returns here. The API itself never redirects, so this is unambiguous.
 */
function sessionExpired(): ApiError {
	if (!reloadingForAuth && typeof location !== 'undefined') {
		reloadingForAuth = true;
		location.reload();
	}
	return new ApiError(401, 'Session expired — signing in…');
}

/** The API's error message: `{detail}` (or `{error}`) when it sent one. */
function bodyDetail(body: unknown): string | null {
	if (body && typeof body === 'object') {
		for (const key of ['detail', 'error'] as const) {
			const value = (body as Record<string, unknown>)[key];
			if (typeof value === 'string' && value) return value;
		}
	}
	return null;
}

/** Android GETs give up after this long without an answer. */
const NATIVE_GET_TIMEOUT_MS = 30_000;

/**
 * fetch() an API path with the session: the browser's cookie on the web, a
 * bearer token in the Android app. Both read a redirect to the sign-in portal
 * as "signed out" (redirect: 'manual'): the web reloads into the login flow;
 * Android refreshes its token once and replays, and if the proxy still turns
 * it away the grant itself is no longer valid.
 *
 * Throws ApiError for sign-in problems; network failures throw as fetch does.
 */
async function sessionFetch(
	path: string,
	init: RequestInit = {},
	timeoutMs?: number
): Promise<Response> {
	if (!isNativeAndroid) {
		const res = await fetch(apiUrl(path), { ...init, redirect: 'manual' });
		if (res.type === 'opaqueredirect') throw sessionExpired();
		return res;
	}

	const method = (init.method ?? 'GET').toUpperCase();
	const timeout = timeoutMs ?? (method === 'GET' ? NATIVE_GET_TIMEOUT_MS : undefined);
	const headers = new Headers(init.headers);
	const send = (authHeader: string) => {
		if (authHeader) headers.set('authorization', authHeader);
		else headers.delete('authorization');
		const signals = [init.signal, timeout ? AbortSignal.timeout(timeout) : null].filter(
			(signal): signal is AbortSignal => !!signal
		);
		return webFetch(apiUrl(path), {
			...init,
			headers,
			redirect: 'manual',
			signal: signals.length > 1 ? AbortSignal.any(signals) : signals[0]
		});
	};

	const authHeader = await getNativeAuthHeader(false);
	if (authHeader === null) throw new ApiError(401, 'Sign in is required.');
	let res = await send(authHeader);
	// The server, not the token's local expiry timestamp, has the last word. A
	// revoked or unexpectedly expired token gets one silent refresh and replay.
	if (nativeAuth.authMode === 'oidc' && (res.status === 401 || res.type === 'opaqueredirect')) {
		const refreshed = await getNativeAuthHeader(true);
		if (!refreshed) throw new ApiError(401, 'Sign in is required.');
		res = await send(refreshed);
		if (res.type === 'opaqueredirect') {
			await rejectNativeGrant();
			throw new ApiError(401, 'Sign in is required.');
		}
	}
	return res;
}

/** An error thrown before any HTTP answer, as an ApiError naming the problem. */
function thrownError(e: unknown): ApiError {
	if (e instanceof ApiError) return e;
	if (e instanceof SessionRefreshError) {
		const offline = typeof navigator !== 'undefined' && navigator.onLine === false;
		return new ApiError(0, e.message, offline ? 'offline' : 'auth-unreachable');
	}
	// No HTTP answer at all: offline, DNS, TLS, timeout, or front door down.
	return new ApiError(0, e instanceof Error ? e.message : 'Network error', problemForThrown(e));
}

/**
 * Every API call goes through here, so this is where the connection store
 * learns whether the mail server is reachable. Any answer from the API itself,
 * error or not, counts as reachable; sign-in failures say nothing either way.
 */
async function request<T>(path: string, init?: RequestInit): Promise<T> {
	return tracked(() => sendRequest<T>(path, init));
}

async function tracked<T>(send: () => Promise<T>): Promise<T> {
	const seq = connection.begin();
	try {
		const result = await send();
		connection.ok(seq);
		return result;
	} catch (e) {
		if (e instanceof ApiError) {
			if (e.connection) connection.failed(seq, e.connection);
			else if (e.status !== 0 && e.status !== 401) connection.ok(seq);
		}
		throw e;
	}
}

async function sendRequest<T>(path: string, init?: RequestInit): Promise<T> {
	let res: Response;
	try {
		res = await sessionFetch(path, init);
	} catch (e) {
		throw thrownError(e);
	}

	if (!res.ok) throw await responseError(res);

	if (res.status === 204) return undefined as T;
	try {
		return (await res.json()) as T;
	} catch (e) {
		// The body stopped arriving (connection lost, timeout) or wasn't JSON.
		if (e instanceof SyntaxError) {
			throw new ApiError(res.status, 'Mail server returned an invalid response.');
		}
		throw thrownError(e);
	}
}

async function responseError(
	res: Response,
	problem: (status: number, body: unknown) => ConnectionProblemKind | null = problemForStatus
): Promise<ApiError> {
	let detail = `${res.status} ${res.statusText}`;
	let body: unknown = null;
	try {
		body = await res.json();
		detail = bodyDetail(body) ?? (typeof body === 'string' ? body : detail);
	} catch {
		// non-JSON error body — keep the status line
	}
	return new ApiError(res.status, detail, problem(res.status, body));
}

/** Formats GET /api/{thread,message}/{id}/export renders. */
export type ExportFormat = 'pdf' | 'md' | 'html' | 'mbox' | 'eml';

/**
 * A downloaded file. The browser holds the bytes as a Blob; on Android they
 * are base64, which is what the Filesystem plugin writes.
 */
export type DownloadedFile = {
	/** From Content-Disposition, or null when the server named none. */
	filename: string | null;
	contentType: string;
} & ({ blob: Blob; base64?: never } | { base64: string; blob?: never });

/** Rendering a long thread to PDF can take a while before the first byte. */
const EXPORT_READ_TIMEOUT_MS = 120_000;

/**
 * Export errors carrying the API's own `{detail}` are the API's answer even as
 * a 504 (a PDF render that timed out): show the detail rather than reporting
 * the mail server as down.
 */
function exportProblem(status: number, body: unknown): ConnectionProblemKind | null {
	if (bodyDetail(body) && !frontDoorCode(body)) return null;
	return problemForStatus(status, body);
}

async function sendFileRequest(path: string): Promise<DownloadedFile> {
	let res: Response;
	try {
		res = await sessionFetch(path, {}, EXPORT_READ_TIMEOUT_MS);
	} catch (e) {
		throw thrownError(e);
	}
	if (!res.ok) throw await responseError(res, exportProblem);
	let blob: Blob;
	try {
		blob = await res.blob();
	} catch (e) {
		throw thrownError(e);
	}
	const file = {
		filename: contentDispositionFilename(res.headers.get('content-disposition')),
		contentType: res.headers.get('content-type') ?? blob.type ?? 'application/octet-stream'
	};
	if (isNativeAndroid) return { ...file, base64: await blobBase64(blob) };
	return { ...file, blob };
}

async function blobBase64(blob: Blob): Promise<string> {
	const bytes = new Uint8Array(await blob.arrayBuffer());
	let binary = '';
	// Chunked: String.fromCharCode with one argument per byte overflows the
	// stack on multi-megabyte files.
	for (let i = 0; i < bytes.length; i += 0x8000) {
		binary += String.fromCharCode(...bytes.subarray(i, i + 0x8000));
	}
	return btoa(binary);
}

/**
 * The filename a Content-Disposition header names: RFC 5987 `filename*`
 * (UTF-8) when present and decodable, else plain `filename`.
 */
export function contentDispositionFilename(header: string | null): string | null {
	if (!header) return null;
	const extended = /filename\*\s*=\s*([^;]+)/i.exec(header);
	if (extended) {
		const value = extended[1].trim().replace(/^"(.*)"$/, '$1');
		const m = /^([\w!#$%&+^`{}~-]*)'[^']*'(.*)$/.exec(value);
		if (m) {
			try {
				const name = decodeURIComponent(m[2]);
				if (name) return name;
			} catch {
				// malformed percent-encoding: fall back to filename=
			}
		}
	}
	const plain = /(?:^|;)\s*filename\s*=\s*("(?:[^"\\]|\\.)*"|[^;]*)/i.exec(header);
	if (!plain) return null;
	let name = plain[1].trim();
	if (name.startsWith('"')) name = name.slice(1, -1).replace(/\\(.)/g, '$1');
	return name || null;
}

const SYNC_BUSY_DETAIL = 'mail sync is still running';
const SYNC_BUSY_RETRY_DELAY_MS = 500;

/**
 * A sync-busy 503 is special: the server guarantees that the mutation did not
 * start, so replaying it is safe. Automatically retry once rather than making
 * the user repeat an action the UI has already applied optimistically.
 */
async function mutationRequest<T>(path: string, init: RequestInit): Promise<T> {
	try {
		return await request<T>(path, init);
	} catch (error) {
		if (
			!(error instanceof ApiError) ||
			error.status !== 503 ||
			!error.detail.toLowerCase().includes(SYNC_BUSY_DETAIL)
		) {
			throw error;
		}
		await new Promise((resolve) => setTimeout(resolve, SYNC_BUSY_RETRY_DELAY_MS));
		return request<T>(path, init);
	}
}

function jsonInit(body: unknown): RequestInit {
	return {
		method: 'POST',
		headers: { 'content-type': 'application/json' },
		body: JSON.stringify(body)
	};
}

function qs(params: Record<string, string | number | undefined>): string {
	const sp = new URLSearchParams();
	for (const [k, v] of Object.entries(params)) {
		if (v !== undefined && v !== null) sp.set(k, String(v));
	}
	const s = sp.toString();
	return s ? `?${s}` : '';
}

export const api = {
	health(): Promise<Health> {
		return request<Health>('/health');
	},

	queries(): Promise<QueryPresets> {
		return request<QueryPresets>('/queries');
	},

	/** Instance + per-account metadata (drives the runtime account model). */
	config(): Promise<InstanceConfig> {
		return request<InstanceConfig>('/config');
	},

	/** User-editable account settings + default send-from account. */
	settings(): Promise<Settings> {
		return request<Settings>('/settings');
	},

	/**
	 * Patch account settings and/or the default send-from account. Additive: an
	 * empty string clears a field to its default; omit a field to leave it. The
	 * server echoes the full settings shape back.
	 */
	updateSettings(body: SettingsUpdate): Promise<Settings> {
		return request<Settings>('/settings', {
			method: 'PUT',
			headers: { 'content-type': 'application/json' },
			body: JSON.stringify(body)
		});
	},

	revision(): Promise<Revision> {
		return request<Revision>('/revision');
	},

	/**
	 * Run a full mail-sync (all accounts) on the server and await completion.
	 * Blocks server-side for the real sync duration (~4–7s), so the client
	 * spinner is honest. Bounded by a 180s abort in case the server hangs
	 * (server-side timeout is 150s).
	 */
	sync(): Promise<SyncResult> {
		return request<SyncResult>('/sync', {
			...jsonInit({}),
			signal: AbortSignal.timeout(180_000)
		});
	},

	/** Raw notmuch query. Pass through unmodified. */
	search(q: string, opts?: { limit?: number; offset?: number }): Promise<ThreadSummary[]> {
		return request<ThreadSummary[]>(
			`/search${qs({ q, limit: opts?.limit, offset: opts?.offset })}`
		);
	},

	/** Count matching messages (the notmuch default). */
	async count(q: string): Promise<number> {
		const r = await request<{ count: number }>(`/count${qs({ q })}`);
		return r.count;
	},

	/** Count matching threads, for badges and totals attached to thread lists. */
	async threadCount(q: string): Promise<number> {
		const r = await request<{ count: number }>(`/count${qs({ q, output: 'threads' })}`);
		return r.count;
	},

	thread(id: string): Promise<Thread> {
		return request<Thread>(`/thread/${encodeURIComponent(id)}`);
	},

	message(mid: string): Promise<Message> {
		return request<Message>(`/message/${encodeURIComponent(mid)}`);
	},

	/**
	 * Download a thread (pdf/md/html/mbox) or one message (pdf/md/html/eml)
	 * rendered for export. PDF rendering can take a few seconds server-side.
	 */
	exportFile(kind: 'thread' | 'message', id: string, format: ExportFormat): Promise<DownloadedFile> {
		return tracked(() =>
			sendFileRequest(`/${kind}/${encodeURIComponent(id)}/export${qs({ format })}`)
		);
	},

	/** URL for a raw part (attachment download / inline cid image). */
	partUrl(mid: string, part: number): string {
		return apiUrl(`/message/${encodeURIComponent(mid)}/part/${part}`);
	},

	/** Register or refresh this installed Android app's current FCM token. */
	registerPushDevice(token: string): Promise<{ ok: boolean }> {
		return request<{ ok: boolean }>('/push/devices', {
			method: 'PUT',
			headers: { 'content-type': 'application/json' },
			body: JSON.stringify({ token, platform: 'android' })
		});
	},

	/**
	 * Tag/untag messages. Two call shapes are accepted:
	 *   - object form: `api.tag({ ids?, threads?, add?, remove? })` — the server
	 *     resolves `threads` (bare notmuch thread ids) to their message ids, so a
	 *     whole thread can be tagged in one round-trip.
	 *   - legacy positional form: `api.tag(ids, { add?, remove? })` — kept for the
	 *     existing message-id call sites (thread page, mark-as-read).
	 */
	tag(
		a: string[] | { ids?: string[]; threads?: string[]; add?: string[]; remove?: string[] },
		opts?: { add?: string[]; remove?: string[] }
	): Promise<{ ok: boolean }> {
		const body = Array.isArray(a)
			? { ids: a, add: opts?.add ?? [], remove: opts?.remove ?? [] }
			: {
					ids: a.ids ?? [],
					threads: a.threads ?? [],
					add: a.add ?? [],
					remove: a.remove ?? []
				};
		return mutationRequest<{ ok: boolean }>('/tag', jsonInit(body));
	},

	/**
	 * Archive messages/threads. Accepts the same two shapes as `tag`:
	 *   - object form: `api.archive({ ids?, threads? })`
	 *   - legacy positional form: `api.archive(ids)`.
	 */
	archive(a: string[] | { ids?: string[]; threads?: string[] }): Promise<MutationResult> {
		const body = Array.isArray(a) ? { ids: a } : { ids: a.ids ?? [], threads: a.threads ?? [] };
		return mutationRequest<MutationResult>('/archive', jsonInit(body));
	},

	/**
	 * Move messages/threads back to the Inbox (undo archive). Same two call
	 * shapes as `archive`. lieer re-adds the `inbox` tag; mbsync moves the
	 * maildir file from Archive back to INBOX. Does not touch read state.
	 */
	unarchive(a: string[] | { ids?: string[]; threads?: string[] }): Promise<MutationResult> {
		const body = Array.isArray(a) ? { ids: a } : { ids: a.ids ?? [], threads: a.threads ?? [] };
		return mutationRequest<MutationResult>('/unarchive', jsonInit(body));
	},

	/**
	 * Snooze messages/threads until `until` (epoch seconds). Server-side this IS
	 * an archive (out of the inbox, marked read) plus a wake-up record; the sync
	 * daemon moves the mail back to the inbox at `until`, to within a couple of
	 * minutes. Same two call shapes and sync-busy replay as `archive`; a `until`
	 * that isn't in the future answers 422. Any later archive / unarchive /
	 * trash / spam move cancels the snooze, so undoing one is `unarchive`.
	 */
	snooze(a: string[] | { ids?: string[]; threads?: string[] }, until: number): Promise<SnoozeResult> {
		const target = Array.isArray(a) ? { ids: a } : { ids: a.ids ?? [], threads: a.threads ?? [] };
		return mutationRequest<SnoozeResult>('/snooze', jsonInit({ ...target, until }));
	},

	/**
	 * Move messages/threads to Trash (recoverable). Same two call shapes as
	 * `archive`. lieer (Gmail-kind) messages get the `trash` tag (moved to the
	 * server Trash on push); mbsync (Migadu-kind) files move into the Trash
	 * maildir. Response is a per-account boolean map (see MutationResult).
	 */
	trash(a: string[] | { ids?: string[]; threads?: string[] }): Promise<MutationResult> {
		const body = Array.isArray(a) ? { ids: a } : { ids: a.ids ?? [], threads: a.threads ?? [] };
		return mutationRequest<MutationResult>('/trash', jsonInit(body));
	},

	/**
	 * Report messages/threads as spam. Same body, response, optimistic semantics
	 * and sync-busy replay as `archive`. lieer: `+spam -inbox` (lieer pushes it as
	 * Gmail's SPAM label = Gmail "Report spam"); mbsync: moves into Junk.
	 */
	spam(a: { ids?: string[]; threads?: string[] }): Promise<MutationResult> {
		return mutationRequest<MutationResult>(
			'/spam',
			jsonInit({ ids: a.ids ?? [], threads: a.threads ?? [] })
		);
	},

	/** Undo a spam report: back to the Inbox (lieer `-spam +inbox`; mbsync Junk → INBOX). */
	notspam(a: { ids?: string[]; threads?: string[] }): Promise<MutationResult> {
		return mutationRequest<MutationResult>(
			'/notspam',
			jsonInit({ ids: a.ids ?? [], threads: a.threads ?? [] })
		);
	},

	/** Blocked-sender patterns, newest first. */
	blocklist(): Promise<Blocklist> {
		return request<Blocklist>('/blocklist');
	},

	/**
	 * Add blocklist patterns (server normalizes + dedupes). `apply_existing`
	 * also moves already-delivered live mail from matching senders to spam;
	 * `moved` reports how many messages that touched.
	 */
	block(body: { patterns: string[]; apply_existing: boolean }): Promise<BlocklistAddResult> {
		return mutationRequest<BlocklistAddResult>('/blocklist', jsonInit(body));
	},

	/** Remove blocklist patterns. Never un-spams anything. */
	unblock(patterns: string[]): Promise<Blocklist> {
		return request<Blocklist>('/blocklist', {
			method: 'DELETE',
			headers: { 'content-type': 'application/json' },
			body: JSON.stringify({ patterns })
		});
	},

	/**
	 * Server-side unsubscribe for a message whose `unsubscribe` offers
	 * one-click or mailto. The server re-reads the headers itself; an http-only
	 * message answers 400 and the client opens the link instead.
	 */
	unsubscribe(id: string): Promise<UnsubscribeResult> {
		return request<UnsubscribeResult>('/unsubscribe', jsonInit({ id }));
	},

	/**
	 * Batch thread snippets. Each pair is a thread id + its newest message
	 * timestamp (the cache-buster). Server groups them into
	 * `threads=tid:ts,tid:ts` and returns `{ threadId: snippet }`. Empty input
	 * short-circuits without a request. Server caps at 100 pairs per call.
	 */
	async snippets(pairs: { thread: string; timestamp: number }[]): Promise<Record<string, string>> {
		if (pairs.length === 0) return {};
		const threads = pairs.map((p) => `${p.thread}:${p.timestamp}`).join(',');
		return request<Record<string, string>>(`/snippets${qs({ threads })}`);
	},

	/** Send is multipart/form-data — caller builds the FormData. */
	send(formData: FormData): Promise<{ ok: boolean; message_id: string }> {
		return request<{ ok: boolean; message_id: string }>('/send', {
			method: 'POST',
			body: formData
		});
	},

	/**
	 * Save a draft. Returns its message-id (and thread, when known). `replaces`
	 * deletes a prior draft by message-id after the new one is written, so a
	 * re-save from the composer supersedes cleanly instead of piling up copies.
	 */
	saveDraft(body: {
		account: string;
		to?: string;
		cc?: string;
		bcc?: string;
		subject?: string;
		body?: string;
		in_reply_to?: string;
		references?: string;
		replaces?: string;
	}): Promise<{ id: string; thread: string | null }> {
		return request<{ id: string; thread: string | null }>('/draft', jsonInit(body));
	},

	/** Delete a draft by message-id (best-effort cleanup after a send). */
	deleteDraft(messageId: string): Promise<void> {
		return request<void>(`/draft/${encodeURIComponent(messageId)}`, { method: 'DELETE' });
	},

	/**
	 * Address autocomplete. Returns two already-ranked/deduped layers:
	 *   - `contacts`: saved macOS Contacts (layer 1),
	 *   - `history`: addresses seen in mail history (layer 2, always available).
	 * Empty `q` yields top suggestions. `limit` caps each layer (server ≤ 25).
	 */
	suggestContacts(q: string, limit = 8): Promise<ContactSuggestions> {
		return request<ContactSuggestions>(`/contacts/suggest${qs({ q, limit })}`);
	},

	/** Contacts subsystem status (permission + counts). */
	contactsStatus(): Promise<ContactsStatus> {
		return request<ContactsStatus>('/contacts/status');
	},

	/** Whether `email` is already in the user's saved contacts. */
	async isContactSaved(email: string): Promise<boolean> {
		const r = await request<{ saved: boolean }>(`/contacts/is-saved${qs({ email })}`);
		return r.saved;
	},

	/**
	 * Save a contact to the user's default macOS Contacts container. Throws
	 * ApiError; `.status === 503` means macOS Contacts access isn't granted yet.
	 */
	addContact(contact: { name: string; email: string }): Promise<{ ok: boolean }> {
		return request<{ ok: boolean }>('/contacts', jsonInit(contact));
	},

	/** Status of browser-based Gmail OAuth client and Lieer account tokens. */
	gmailOAuthStatus(): Promise<GmailOAuthStatus> {
		return request<GmailOAuthStatus>('/oauth/gmail/status');
	},

	/** Upload a Google OAuth client JSON file (web or installed). */
	uploadGmailOAuthClient(clientJson: string): Promise<GmailOAuthStatus> {
		return request<GmailOAuthStatus>('/oauth/gmail/client', {
			method: 'PUT',
			headers: { 'content-type': 'application/json' },
			body: JSON.stringify({ client_json: clientJson })
		});
	},

	/** Start a browser OAuth flow for one Lieer Gmail account. */
	startGmailOAuth(account: string): Promise<{ authorize_url: string; redirect_uri: string }> {
		return request<{ authorize_url: string; redirect_uri: string }>(
			'/oauth/gmail/start',
			jsonInit({ account })
		);
	},

	/** Fetch (or auto-generate) the instance's VAPID public key for Web Push. */
	webPushVapidKey(): Promise<{ public_key: string }> {
		return request<{ public_key: string }>('/push/web/vapid-key');
	},

	/** Register a browser PushSubscription with the server. */
	registerWebPush(sub: WebPushSubscriptionPayload): Promise<{ ok: boolean }> {
		return request<{ ok: boolean }>('/push/web/subscriptions', {
			method: 'PUT',
			headers: { 'content-type': 'application/json' },
			body: JSON.stringify(sub)
		});
	},

	/** Unregister a browser PushSubscription endpoint. */
	unregisterWebPush(endpoint: string): Promise<{ ok: boolean }> {
		return request<{ ok: boolean }>('/push/web/subscriptions', {
			method: 'DELETE',
			headers: { 'content-type': 'application/json' },
			body: JSON.stringify({ endpoint })
		});
	}
};
