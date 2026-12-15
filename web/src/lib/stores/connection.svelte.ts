// Whether the app can currently reach the mail server, and if not, why.
//
// Every API request reports its outcome here (see request() in api.ts). A
// reverse proxy can tag failures it generates itself with a `code` in the JSON
// body so the app can distinguish an unreachable mail host from a down API.
// Failures that never reach the proxy (no network, DNS, timeouts) are
// classified from the thrown error.

export type ConnectionProblemKind =
	| 'offline'
	| 'unreachable'
	| 'timeout'
	| 'mail-host-unreachable'
	| 'mail-server-down'
	| 'auth-unreachable';

export interface ConnectionProblem {
	kind: ConnectionProblemKind;
	/** Short label for the sync-status button. */
	title: string;
	/** One-sentence explanation for the popover and the empty list. */
	detail: string;
	/** ms epoch of the first failure in this outage. */
	since: number;
}

/** Codes the front door puts in the JSON body of errors it generates. */
const FRONT_DOOR_CODES = new Set<ConnectionProblemKind>([
	'mail-host-unreachable',
	'mail-server-down',
	'auth-unreachable'
]);

import { getNativeApiOrigin } from '#lib/native-auth.svelte.ts';

function serverHost(): string {
	const origin = getNativeApiOrigin();
	try {
		if (origin) return new URL(origin).host;
	} catch {
		// fall through
	}
	return typeof location !== 'undefined' ? location.host : 'the mail server';
}

function describe(kind: ConnectionProblemKind): { title: string; detail: string } {
	switch (kind) {
		case 'offline':
			return { title: "You're offline", detail: 'Mail will load when your connection is back.' };
		case 'unreachable':
			return {
				title: "Can't reach the mail server",
				detail: `No answer from ${serverHost()}. Check your connection.`
			};
		case 'timeout':
			return {
				title: 'Mail server is slow to respond',
				detail: `${serverHost()} took too long to answer.`
			};
		case 'mail-host-unreachable':
			return {
				title: "Can't reach the mail host",
				detail:
					"The proxy can't connect to the mail host right now. Check that the host and its tunnel are online."
			};
		case 'mail-server-down':
			return {
				title: 'Mail server not responding',
				detail: 'The mail host is reachable, but the mail API on it is not answering.'
			};
		case 'auth-unreachable':
			return {
				title: 'Sign-in service not responding',
				detail: "The front door can't check your sign-in right now."
			};
	}
}

/** The front-door code in an error response body, if any. */
export function frontDoorCode(body: unknown): ConnectionProblemKind | null {
	let value: unknown = body;
	if (typeof value === 'string') {
		try {
			value = JSON.parse(value);
		} catch {
			return null;
		}
	}
	if (!value || typeof value !== 'object') return null;
	const code = (value as { code?: unknown }).code;
	return typeof code === 'string' && FRONT_DOOR_CODES.has(code as ConnectionProblemKind)
		? (code as ConnectionProblemKind)
		: null;
}

/**
 * Classify an HTTP error status. A 502/504 without a front-door code came from
 * an upstream proxy whose mail API isn't answering. Other statuses are the
 * API's own answers.
 */
export function problemForStatus(status: number, body: unknown): ConnectionProblemKind | null {
	const code = frontDoorCode(body);
	if (code) return code;
	if (status === 502 || status === 504) return 'mail-server-down';
	return null;
}

/** Classify a request that threw before any HTTP response arrived. */
export function problemForThrown(error: unknown): ConnectionProblemKind | null {
	const name = error instanceof Error ? error.name : '';
	// Caller-initiated aborts are not connection problems.
	if (name === 'AbortError') return null;
	if (typeof navigator !== 'undefined' && navigator.onLine === false) return 'offline';
	const message = error instanceof Error ? error.message : String(error);
	if (name === 'TimeoutError' || /timed? ?out|timeout/i.test(message)) return 'timeout';
	return 'unreachable';
}

export function connectionMessage(kind: ConnectionProblemKind): string {
	const { title, detail } = describe(kind);
	return `${title}. ${detail}`;
}

class ConnectionStore {
	problem = $state<ConnectionProblem | null>(null);
	/** ms epoch of the last request that reached the API. */
	lastOkAt = $state<number | null>(null);

	#seq = 0;
	#lastOkSeq = 0;
	#lastFailSeq = 0;

	/** Call when a request starts; pass the result to ok()/failed(). */
	begin(): number {
		return ++this.#seq;
	}

	/** The request reached the API (any API answer, including API errors). */
	ok(seq: number): void {
		this.lastOkAt = Date.now();
		this.#lastOkSeq = Math.max(this.#lastOkSeq, seq);
		// A request that started before the latest failure says nothing about now.
		if (this.problem && seq > this.#lastFailSeq) this.problem = null;
	}

	failed(seq: number, kind: ConnectionProblemKind): void {
		// A newer request already got through; this one is old news.
		if (seq < this.#lastOkSeq) return;
		this.#lastFailSeq = Math.max(this.#lastFailSeq, seq);
		const since = this.problem?.since ?? Date.now();
		if (this.problem?.kind === kind) return;
		this.problem = { kind, ...describe(kind), since };
	}
}

export const connection = new ConnectionStore();
