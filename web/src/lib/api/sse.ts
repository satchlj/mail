import {
	getNativeApiOrigin,
	getNativeAuthHeader,
	isNativeAndroid,
	nativeAuth,
	webFetch
} from '../native-auth.svelte';

export interface RevisionStreamHandlers {
	onRevision(revision: number): void;
	/** The stream is connected; revision polling can pause. */
	onOpen(): void;
	/** The stream dropped; poll until it reconnects. */
	onError(): void;
}

function eventsUrl(): string {
	return `${getNativeApiOrigin()}/api/events`;
}

/**
 * Follow GET /api/events, the server-sent revision stream, until the returned
 * function is called. Returns null where streaming isn't possible.
 *
 * In a browser the session cookie authenticates, so EventSource does. The
 * Android app authenticates with a bearer/basic header, which EventSource can't
 * send, so there it streams with fetch and parses the events itself.
 */
export function openRevisionStream(h: RevisionStreamHandlers): (() => void) | null {
	if (!isNativeAndroid) {
		if (typeof EventSource === 'undefined') return null;
		const source = new EventSource(eventsUrl());
		source.addEventListener('open', () => h.onOpen());
		source.addEventListener('error', () => h.onError());
		source.addEventListener('revision', (e) => {
			const revision = parseRevisionEvent((e as MessageEvent<string>).data);
			if (revision !== null) h.onRevision(revision);
		});
		return () => source.close();
	}

	if (typeof ReadableStream === 'undefined') return null;
	const abort = new AbortController();
	const INITIAL_RETRY_MS = 5_000;
	const MAX_RETRY_MS = 30_000;
	void (async () => {
		let refresh = false;
		let retryMs = INITIAL_RETRY_MS;
		while (!abort.signal.aborted) {
			try {
				const authHeader: string | null = await getNativeAuthHeader(refresh);
				refresh = false;
				if (authHeader === null) throw new Error('signed out');
				const headers: Record<string, string> = { accept: 'text/event-stream' };
				if (authHeader) headers.authorization = authHeader;
				const res: Response = await webFetch(eventsUrl(), {
					headers,
					redirect: 'manual',
					cache: 'no-store',
					signal: abort.signal
				});
				if (!res.ok || !res.body) {
					// An expired token comes back as 401 or a redirect to sign-in.
					refresh =
						nativeAuth.authMode === 'oidc' &&
						(res.status === 401 || res.type === 'opaqueredirect');
					throw new Error(`events: ${res.status}`);
				}
				retryMs = INITIAL_RETRY_MS;
				h.onOpen();
				await readEventStream(
					res.body,
					(event, data) => {
						if (event !== 'revision') return;
						const revision = parseRevisionEvent(data);
						if (revision !== null) h.onRevision(revision);
					},
					abort.signal
				);
			} catch {
				// fall through to the retry below
			}
			if (abort.signal.aborted) return;
			h.onError();
			await sleepWithAbort(retryMs, abort.signal);
			retryMs = Math.min(retryMs * 2, MAX_RETRY_MS);
		}
	})();
	return () => abort.abort();
}

function sleepWithAbort(ms: number, signal: AbortSignal): Promise<void> {
	if (signal.aborted) return Promise.resolve();
	return new Promise((resolve) => {
		const onAbort = () => {
			clearTimeout(timer);
			resolve();
		};
		const timer = setTimeout(() => {
			signal.removeEventListener('abort', onAbort);
			resolve();
		}, ms);
		signal.addEventListener('abort', onAbort, { once: true });
	});
}

function parseRevisionEvent(data: string): number | null {
	try {
		const { revision } = JSON.parse(data) as { revision?: unknown };
		return typeof revision === 'number' ? revision : null;
	} catch {
		return null;
	}
}

/** Read a text/event-stream body, calling onEvent for each complete event. */
async function readEventStream(
	body: ReadableStream<Uint8Array>,
	onEvent: (event: string, data: string) => void,
	signal?: AbortSignal
): Promise<void> {
	const reader = body.getReader();
	const onAbort = () => {
		void reader.cancel().catch(() => {});
	};
	signal?.addEventListener('abort', onAbort, { once: true });
	const decoder = new TextDecoder();
	let buffer = '';
	try {
		for (;;) {
			if (signal?.aborted) return;
			const { value, done } = await reader.read();
			if (done) return;
			buffer += decoder.decode(value, { stream: true }).replace(/\r\n?/g, '\n');
			let end: number;
			while ((end = buffer.indexOf('\n\n')) !== -1) {
				const block = buffer.slice(0, end);
				buffer = buffer.slice(end + 2);
				let event = 'message';
				const data: string[] = [];
				for (const line of block.split('\n')) {
					if (line.startsWith('event:')) event = line.slice(6).trim();
					else if (line.startsWith('data:')) data.push(line.slice(5).replace(/^ /, ''));
				}
				if (data.length) onEvent(event, data.join('\n'));
			}
		}
	} finally {
		signal?.removeEventListener('abort', onAbort);
		reader.releaseLock();
	}
}
