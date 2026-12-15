// Shared types for unified-mail. Mirrors server/app.py response shapes.
// Skeleton agent owns this file; downstream agents import from here.

/**
 * Runtime account metadata (one per configured account), from GET /api/config.
 * The account model is instance data — NOT a compile-time union — so the same
 * build serves any number of configured accounts. `name`/`tag` mirror the
 * server config (and the `/api/queries` key + notmuch `tag:` value); `kind`
 * drives client-side archive/trash undo semantics.
 */
export interface AccountMeta {
	name: string;
	tag: string;
	kind: 'lieer' | 'mbsync';
	label: string;
	short_label: string;
	address: string | null;
	/**
	 * Optional sender display name (from GET/PUT /api/settings, patched onto the
	 * config-derived meta by AccountsStore.applySettings). Not carried by
	 * /api/config, so absent until settings load; empty/null means "send as bare
	 * address".
	 */
	display_name?: string | null;
}

/**
 * One account row in GET /api/settings. Mirrors AccountMeta's identity fields
 * plus the user-editable display name; `address` is always present here (the
 * settings surface only lists real send-from accounts).
 */
export interface SettingsAccount {
	name: string;
	address: string;
	label: string;
	short_label: string;
	display_name: string | null;
}

/**
 * GET /api/settings (and the PUT response). The editable account metadata plus
 * the default send-from account NAME (`null` = fall back to the first account).
 */
export interface Settings {
	accounts: SettingsAccount[];
	default_from: string | null;
}

/**
 * PUT /api/settings body. Every field is optional and additive — an empty
 * string clears a field back to its default; `default_from: null` clears the
 * default send-from back to "first account".
 */
export interface SettingsUpdate {
	accounts?: Record<
		string,
		{ display_name?: string; label?: string; short_label?: string }
	>;
	default_from?: string | null;
}

/** GET /api/config. Instance name + ordered account list. */
export interface InstanceConfig {
	instance: string;
	accounts: AccountMeta[];
}

/** GET /api/search → ThreadSummary[]. Sorted newest-first. */
export interface ThreadSummary {
	thread: string;
	timestamp: number; // epoch seconds
	date_relative: string;
	matched: number;
	total: number;
	authors: string;
	subject: string;
	tags: string[];
	/**
	 * Server-computed: does this thread have a message in an INBOX location?
	 * Correct for BOTH account kinds — lieer inboxness is `tag:inbox`, but
	 * mbsync inboxness is folder-based (notmuch never tags it `inbox`). Drives
	 * the context-aware Archive vs Move-to-Inbox affordance. Optional so an old
	 * server (no field) falls back to the legacy tags-based check client-side.
	 */
	in_inbox?: boolean;
	/**
	 * Wake-up time (epoch seconds) while the thread is snoozed: archived now,
	 * moved back to the inbox by the sync daemon at this time. Absent when not
	 * snoozed (or on a server without snooze).
	 */
	snoozed_until?: number;
}

/** One attachment part on a Message. */
export interface Attachment {
	part: number;
	filename: string;
	content_type: string;
	size: number | null;
}

/** GET /api/message/{mid}, and entries in GET /api/thread/{id}.messages. */
export interface Message {
	id: string;
	timestamp: number; // epoch seconds
	tags: string[];
	from: string | null;
	reply_to?: string | null;
	to: string | null;
	cc: string | null;
	subject: string | null;
	date: string | null; // raw Date header string
	attachments: Attachment[];
	body_html: string | null;
	body_text: string | null;
	depth: number;
	/**
	 * Parsed `List-Unsubscribe` (+ `List-Unsubscribe-Post`). `null`/absent when
	 * the message carries no unsubscribe header (or an old server omits it).
	 */
	unsubscribe?: Unsubscribe | null;
}

/**
 * A message's unsubscribe options. `one_click` (RFC 8058) means the server can
 * unsubscribe with a single POST to the https URI; otherwise `mailto` lets the
 * server send an unsubscribe email; `http` alone means the user has to visit
 * the sender's page.
 */
export interface Unsubscribe {
	one_click: boolean;
	http: string | null;
	mailto: string | null;
}

/** POST /api/unsubscribe success. */
export interface UnsubscribeResult {
	ok: boolean;
	method: 'one_click' | 'mailto';
}

/** One blocklist entry. `pattern` is lowercase; `*` matches any run. */
export interface BlockedSender {
	pattern: string;
	created_at: number; // epoch seconds
}

/** GET/DELETE /api/blocklist. Newest first. */
export interface Blocklist {
	blocked: BlockedSender[];
}

/** POST /api/blocklist: the full list plus how many messages moved to spam. */
export interface BlocklistAddResult extends Blocklist {
	moved: number;
}

/** GET /api/thread/{id}. */
export interface Thread {
	thread_id: string;
	messages: Message[];
	/**
	 * Server-computed inboxness for the whole thread (see ThreadSummary.in_inbox).
	 * Optional: an old server omits it, and the client falls back to the legacy
	 * tags-based check.
	 */
	in_inbox?: boolean;
	/** Wake-up time (epoch seconds) while snoozed (see ThreadSummary.snoozed_until). */
	snoozed_until?: number;
}

/** Per-account sync state inside Health.accounts. Epochs in seconds. */
export interface SyncState {
	last_attempt?: number;
	last_exit?: number;
	last_duration?: number;
	last_success?: number;
}

/** GET /api/revision, and Health.db. */
export interface Revision {
	count: number;
	uuid: string;
	revision: number;
}

/** GET /api/health. Per-account sync state keyed by account name. */
export interface Health {
	accounts: Record<string, SyncState>;
	db: Revision;
	now: number; // epoch seconds
	counts: { inbox: number; unread: number };
}

/** One account's outcome inside a SyncResult. `attempted` is false for accounts
 * this run didn't touch (e.g. only some accounts ran). */
export interface SyncAccountResult {
	exit: number | null;
	duration: number | null;
	attempted: boolean;
}

/**
 * POST /api/sync. The server runs mail-sync to completion and reports:
 *   - `ran`: a fresh run executed here (false on the busy path).
 *   - `busy`: another run (usually the launchd daemon) held the lock; we waited
 *     on it instead of starting our own.
 *   - `ok`: the run succeeded (all accounts exit 0), or — on the busy path — the
 *     run we waited on finished within the window.
 *   - `timeout`: the run (or our wait) exceeded its deadline.
 *   - `results`: per-account outcome, keyed by account name.
 *   - `revision`: the notmuch DB revision after the run.
 */
export interface SyncResult {
	ran: boolean;
	busy: boolean;
	ok: boolean;
	timeout: boolean;
	results: Record<string, SyncAccountResult>;
	revision: number;
}

/** One folder preset map: folder name → raw notmuch query string. */
export type FolderMap = Record<string, string>;

/**
 * GET /api/queries. Always carries a `unified` map; the remaining keys are one
 * FolderMap per configured account (keyed by account name), so the shape is
 * instance-agnostic — one key per configured account.
 */
export type QueryPresets = { unified: FolderMap } & Record<string, FolderMap>;

/** Folders selectable in the unified sidebar (URL `folder` param values). */
export type Folder = 'inbox' | 'unread' | 'flagged' | 'sent' | 'drafts' | 'all' | 'spam';

/**
 * Account filter (URL `account` param value): the sentinel `'all'` or an
 * account tag. Validated at runtime against the loaded account list rather
 * than a compile-time union.
 */
export type AccountFilter = string;

export const FOLDER_ORDER: Folder[] = [
	'inbox',
	'unread',
	'flagged',
	'sent',
	'drafts',
	'all',
	'spam'
];

export interface GmailAccountOAuthStatus {
	name: string;
	label: string;
	address: string;
	connected: boolean;
	has_refresh_token: boolean;
	expiry?: string;
}

export interface GmailOAuthStatus {
	client_configured: boolean;
	client_type?: 'web' | 'installed';
	client_path: string;
	redirect_uri: string;
	accounts: GmailAccountOAuthStatus[];
}

export interface WebPushSubscriptionPayload {
	endpoint: string;
	keys: {
		p256dh: string;
		auth: string;
	};
}
