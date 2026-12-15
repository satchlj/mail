<script lang="ts">
	// Sandboxed HTML email renderer. The server already sanitized body_html
	// (scripts/forms stripped) and rewrote inline cid images to
	// /api/message/<mid>/part/<n>. Remote images arrive as
	// <img data-remote-src="https://…"> with no src — blocked by default.
	//
	// This component:
	//  - injects body_html into an iframe via srcdoc, always rendering on a
	//    white card (even in dark mode), like Fastmail.
	//  - auto-sizes the iframe to its content (on load + ResizeObserver).
	//  - shows a "remote images blocked" banner and can load them on demand,
	//    with a per-sender "always load" trust list in localStorage.
	import { untrack } from 'svelte';
	import { apiOrigin } from '#lib/api.ts';
	import { openEmailLink } from '#lib/native.ts';
	import { isNativeAndroid } from '#lib/native-auth.svelte.ts';

	let {
		html,
		senderEmail = ''
	}: { html: string; senderEmail?: string } = $props();

	const TRUSTED_KEY = 'mail.trusted-senders';

	// The sandbox reset per SPEC. HTML emails render on white, dark text, blue
	// links, images capped to width. body margin gives a little breathing room.
	// Reading surface is serif (mockup): the app font 'IBM Plex Serif' can't load
	// inside a sandboxed same-origin-blocked iframe, so this falls back to Georgia.
	//
	// Defensive responsive rules (change 5): cap media at the content width so a
	// stray huge image doesn't force horizontal panning, but DON'T squash tables —
	// wide fixed-width tables (600–700px marketing emails) keep their natural width
	// and resize() scales the whole iframe down to fit the box (Gmail/Apple Mail
	// style). Only pathologically wide content (scale below the floor) falls back to
	// panning via the wrapper's overflow-x. word-break keeps long strings in.
	const reset = `html,body{overflow-x:visible}
body{margin:8px;font:15.5px/1.66 'IBM Plex Serif',Georgia,serif;color:#1a1a1a;background:#fff;word-break:break-word}
img,video{max-width:100%;height:auto} a{color:#2563eb}
.um-quote-folded{display:none!important}`;

	// Common markers for a trailing quoted block (the earlier thread quoted below
	// a top-posted reply), by client. We fold the LAST such candidate iff nothing
	// substantive follows it in document order (interleaved replies fold nothing).
	const QUOTE_SELECTORS = [
		'div.gmail_quote_container',
		'div.gmail_quote',
		'blockquote[type="cite"]', // Apple Mail
		'div.moz-cite-prefix', // Thunderbird (prefix + following blockquote)
		'#divRplyFwdMsg', // Outlook (this + all following siblings)
		'div.yahoo_quoted'
	];

	// Detect remote images (server tags them with data-remote-src). String match
	// on the source so we can decide whether to show the banner before mount.
	const hasRemote = $derived(/data-remote-src\s*=/.test(html));

	function readTrusted(): string[] {
		try {
			const raw = localStorage.getItem(TRUSTED_KEY);
			const parsed = raw ? JSON.parse(raw) : [];
			return Array.isArray(parsed) ? parsed.map((s) => String(s).toLowerCase()) : [];
		} catch {
			return [];
		}
	}

	function isTrusted(email: string): boolean {
		if (!email) return false;
		return readTrusted().includes(email.toLowerCase());
	}

	function trustSender(email: string): void {
		if (!email) return;
		try {
			const list = readTrusted();
			const lower = email.toLowerCase();
			if (!list.includes(lower)) {
				list.push(lower);
				localStorage.setItem(TRUSTED_KEY, JSON.stringify(list));
			}
		} catch {
			// localStorage unavailable (private mode) — non-fatal.
		}
	}

	let iframe = $state<HTMLIFrameElement | null>(null);
	// Once true, the banner is dismissed and the iframe CSP relaxes img-src to
	// permit remote images.
	let imagesLoaded = $state(false);
	let resizeObserver: ResizeObserver | null = null;

	// Trailing-quote fold. `hasFoldableQuote` is set true in onLoad when a foldable
	// quoted tail is found; `quotedHidden` is the desired display state (default
	// hidden). Because the iframe re-renders when `html` or `imagesLoaded` changes
	// and onLoad re-runs, this state is the source of truth and is re-applied on
	// every load.
	let hasFoldableQuote = $state(false);
	let quotedHidden = $state(true);

	// Desktop browsers can create the requested new tab. Android uses the explicit
	// click bridge installed in onLoad() below; `_self` is only the inert fallback
	// for WebViews that do not implement popup windows.
	const linkTarget = isNativeAndroid ? '_self' : '_blank';
	const csp = $derived.by(() => {
		if (imagesLoaded) {
			return "default-src 'none'; style-src 'unsafe-inline'; font-src data:; img-src 'self' data: cid: http: https:";
		}
		const origin = apiOrigin().replace(/["';\s]/g, '');
		const extra = origin ? ` ${origin}` : '';
		return `default-src 'none'; style-src 'unsafe-inline'; font-src data:; img-src 'self' data: cid:${extra}`;
	});
	const srcdoc = $derived(
		`<!doctype html><html><head><meta charset=utf-8><meta http-equiv="Content-Security-Policy" content="${csp}"><base href="${apiOrigin()}/" target="${linkTarget}"><style>${reset}</style></head><body>${html}</body></html>`
	);

	const showBanner = $derived(hasRemote && !imagesLoaded);

	/** Swap every data-remote-src back into a real src inside the iframe doc. */
	function loadRemoteImages(): void {
		const doc = iframe?.contentDocument;
		if (!doc) return;
		for (const el of doc.querySelectorAll('[data-remote-src]')) {
			const src = el.getAttribute('data-remote-src');
			if (src) {
				el.setAttribute('src', src);
				el.removeAttribute('data-remote-src');
			}
		}
	}

	function loadImages(): void {
		// Flipping imagesLoaded updates srcdoc's meta CSP (meta CSP cannot be
		// relaxed dynamically on an already-parsed document); onLoad() then swaps
		// data-remote-src -> src and re-measures.
		imagesLoaded = true;
	}

	function alwaysLoad(): void {
		trustSender(senderEmail);
		loadImages();
	}

	// Below this scale, shrinking to fit makes the email unreadable — fall back to
	// panning instead (e.g. >~870px of content in a 390px box).
	const MIN_SCALE = 0.45;

	/**
	 * Fit the iframe to its document (min 40px tall). Width: narrow emails stay at
	 * 100% of the box. When the content is wider than the box (fixed-width tables,
	 * big layouts) we render at natural width and scale the whole iframe DOWN with a
	 * CSS transform so it fits without horizontal scrolling (Gmail/Apple Mail style),
	 * compensating with negative margins so the transformed box leaves no dead space
	 * or scrollbar. Only if the required scale drops below MIN_SCALE do we fall back
	 * to widening the iframe and letting the wrapper (overflow-x:auto) pan.
	 *
	 * Idempotent: the reset at the top (width 100%, cleared transform/margins) means
	 * every re-run measures the natural content afresh. The transform/margins live on
	 * the iframe element, not the observed documentElement, so the ResizeObserver
	 * that calls resize() can't feed back into itself through these mutations.
	 */
	function resize(): void {
		const el = iframe;
		const doc = el?.contentDocument;
		if (!el || !doc?.documentElement) return;
		// Reset measurement state so we read the natural content, not the results of
		// a previous scaled/widened pass.
		el.style.width = '100%';
		el.style.transform = '';
		el.style.marginRight = '';
		el.style.marginBottom = '';
		const contentWidth = doc.documentElement.scrollWidth;
		const boxWidth = el.clientWidth || contentWidth;
		if (contentWidth <= boxWidth + 1) {
			// Fits already — plain auto-size, no transform.
			el.style.height = `${Math.max(40, doc.documentElement.scrollHeight)}px`;
			return;
		}
		const scale = boxWidth / contentWidth;
		if (scale >= MIN_SCALE) {
			// Render at natural width, then scale the whole frame down to fit.
			el.style.width = `${contentWidth}px`;
			const h = Math.max(40, doc.documentElement.scrollHeight);
			el.style.height = `${h}px`;
			el.style.transform = `scale(${scale})`;
			el.style.transformOrigin = '0 0';
			// A transform doesn't shrink the layout box, so pull the box in by the
			// difference between natural and scaled size: no wrapper scrollbar, and no
			// dead vertical space below (the quote toggle then sits at the visual edge).
			el.style.marginRight = `${-(contentWidth - boxWidth)}px`;
			el.style.marginBottom = `${-(h - h * scale)}px`;
		} else {
			// Too wide to shrink readably — widen and let the wrapper pan.
			el.style.width = `${contentWidth}px`;
			el.style.height = `${Math.max(40, doc.documentElement.scrollHeight)}px`;
		}
	}

	/**
	 * Find the trailing quoted-tail element to fold (or null). Picks the LAST
	 * matching candidate that is a reasonably top-level container, then verifies
	 * nothing substantive follows it in document order — if any element/text node
	 * with visible non-whitespace text exists after the container (Outlook: after
	 * its last following sibling), the reply is interleaved and we fold nothing.
	 */
	function findQuoteContainer(doc: Document): HTMLElement | null {
		const body = doc.body;
		if (!body) return null;
		const anySelector = QUOTE_SELECTORS.join(',');
		const matches: HTMLElement[] = [];
		for (const sel of QUOTE_SELECTORS) {
			for (const el of doc.querySelectorAll<HTMLElement>(sel)) {
				// Skip nested candidates (a quote inside another quote) — keep the
				// outermost so we fold the whole tail, not an inner fragment.
				if (el.parentElement?.closest(anySelector)) continue;
				matches.push(el);
			}
		}
		if (matches.length === 0) return null;
		// The LAST candidate in document order is the trailing block.
		matches.sort((a, b) =>
			a.compareDocumentPosition(b) & Node.DOCUMENT_POSITION_FOLLOWING ? -1 : 1
		);
		const container = matches[matches.length - 1];

		// Outlook's #divRplyFwdMsg and Thunderbird's moz-cite-prefix are followed
		// by sibling nodes that ARE the quote; treat the end of the container's
		// trailing siblings as the fold boundary. For the general case the boundary
		// is the container itself.
		const foldEnd = lastFoldedNode(container);

		// Verify nothing substantive follows the fold boundary.
		if (hasVisibleTextAfter(body, foldEnd)) return null;
		return container;
	}

	/** For prefix-style markers (Outlook, Thunderbird) the quote is the container's
	 *  following siblings; the fold reaches the last of them. Otherwise the fold
	 *  ends at the container itself. */
	function lastFoldedNode(container: HTMLElement): Node {
		const prefixStyle =
			container.id === 'divRplyFwdMsg' || container.classList.contains('moz-cite-prefix');
		if (!prefixStyle) return container;
		let last: Node = container;
		let sib: Node | null = container.nextSibling;
		while (sib) {
			last = sib;
			sib = sib.nextSibling;
		}
		return last;
	}

	/** Is there any text node with visible non-whitespace text strictly AFTER
	 *  `boundary` in document order, excluding the boundary's own descendants?
	 *  compareDocumentPosition does the ordering: contained nodes also report
	 *  FOLLOWING, so CONTAINED_BY is excluded explicitly. (The boundary can be a
	 *  text node in the prefix-sibling case — a text node never contains others,
	 *  so the exclusion is trivially safe there.) */
	function hasVisibleTextAfter(root: HTMLElement, boundary: Node): boolean {
		// Walk with the iframe doc's own factory (root lives in the contentDocument).
		const walker = (root.ownerDocument ?? document).createTreeWalker(root, NodeFilter.SHOW_TEXT);
		let node: Node | null;
		while ((node = walker.nextNode())) {
			const pos = boundary.compareDocumentPosition(node);
			if (!(pos & Node.DOCUMENT_POSITION_FOLLOWING) || pos & Node.DOCUMENT_POSITION_CONTAINED_BY)
				continue;
			if ((node.textContent ?? '').trim() !== '') return true;
		}
		return false;
	}

	/** Add/remove the injected fold class per `quotedHidden`, on the found tail. */
	function applyQuoteFold(doc: Document): void {
		const targets = doc.querySelectorAll('[data-um-quote]');
		for (const el of targets) el.classList.toggle('um-quote-folded', quotedHidden);
	}

	/** Tag the quote container (and, for prefix-style markers, its trailing
	 *  siblings) with data-um-quote so applyQuoteFold can toggle them together. */
	function tagQuoteTail(container: HTMLElement): void {
		const prefixStyle =
			container.id === 'divRplyFwdMsg' || container.classList.contains('moz-cite-prefix');
		container.setAttribute('data-um-quote', '');
		if (prefixStyle) {
			let sib = container.nextElementSibling;
			while (sib) {
				sib.setAttribute('data-um-quote', '');
				sib = sib.nextElementSibling;
			}
		}
	}

	function toggleQuote(): void {
		quotedHidden = !quotedHidden;
		const doc = iframe?.contentDocument;
		if (doc) {
			applyQuoteFold(doc);
			queueMicrotask(resize);
		}
	}

	function onLoad(): void {
		const doc = iframe?.contentDocument;
		if (doc && isNativeAndroid) {
			doc.addEventListener('click', (event) => {
				const target = event.target;
				// Iframe nodes belong to a different JS realm, so `instanceof Element`
				// against the outer window is false even for a real anchor/child node.
				if (!target || typeof (target as Element).closest !== 'function') return;
				const link = (target as Element).closest<HTMLAnchorElement>('a[href]');
				if (!link || !openEmailLink(link.href)) return;
				event.preventDefault();
				event.stopPropagation();
			});
		}
		// When remote images are permitted (clicked "Load images" or trusted
		// sender), the iframe already loaded with the relaxed img-src CSP; swap
		// data-remote-src -> src now before first paint settles.
		if (doc && hasRemote && untrack(() => imagesLoaded)) {
			loadRemoteImages();
		}
		// Detect + re-apply the trailing-quote fold. The srcdoc re-renders on html
		// change, so we re-tag and re-apply the desired (Svelte-held) state here,
		// BEFORE resize so the measured height reflects the folded layout.
		hasFoldableQuote = false;
		if (doc) {
			const container = findQuoteContainer(doc);
			if (container) {
				tagQuoteTail(container);
				applyQuoteFold(doc);
				hasFoldableQuote = true;
			}
		}
		resize();
		// Watch the document for late layout shifts (web fonts, images decoding).
		resizeObserver?.disconnect();
		if (doc?.documentElement && typeof ResizeObserver !== 'undefined') {
			resizeObserver = new ResizeObserver(() => resize());
			resizeObserver.observe(doc.documentElement);
		}
	}

	$effect(() => {
		// Reset load & quote state whenever the message body or sender changes
		// (NOT when toggling imagesLoaded, which intentionally re-renders srcdoc
		// with a relaxed CSP while keeping quotedHidden intact).
		html;
		const trusted = isTrusted(senderEmail);
		imagesLoaded = trusted;
		quotedHidden = true;
		return () => {
			resizeObserver?.disconnect();
			resizeObserver = null;
		};
	});
</script>

<!--
  The email renders inside a single rounded BORDER card (like Fastmail), so the
  white iframe has a visible edge even in light mode. The optional remote-images
  banner sits inside the same card, above the frame, divided by a border.
-->
<!-- Below md: no border/radius so the email body sits inside the thread card's
     single hairline instead of a second concentric box. Desktop keeps the
     Fastmail-style bordered card. -->
<div class="overflow-hidden md:rounded-lg md:border">
	{#if showBanner}
		<div
			class="flex flex-wrap items-center gap-x-2 gap-y-1 border-b bg-muted/50 px-3 py-1.5 text-xs text-muted-foreground"
		>
			<span>Remote images blocked</span>
			<span aria-hidden="true">·</span>
			<button
				type="button"
				class="font-medium text-foreground underline-offset-2 hover:underline"
				onclick={loadImages}
			>
				Load images
			</button>
			{#if senderEmail}
				<span aria-hidden="true">·</span>
				<button
					type="button"
					class="font-medium text-foreground underline-offset-2 hover:underline"
					onclick={alwaysLoad}
				>
					Always load from this sender
				</button>
			{/if}
		</div>
	{/if}

	<!--
	  Horizontal scroll container (change 5): wide fixed-width emails are normally
	  scaled down by resize() to fit this box, so overflow-x:auto stays dormant. It
	  only engages as the fallback for content too wide to shrink readably (scale
	  below MIN_SCALE), which resize() widens the iframe for so the user can pan. The
	  PAGE body never scrolls sideways — only this container does. Vertical stays
	  auto-sized (no y-scroll here).
	  sandbox is intentionally WITHOUT allow-scripts: combined with
	  allow-same-origin that would let email JS reach same-origin cookies/DOM.
	  The sanitizer already stripped scripts; this is defense in depth.
	-->
	<div class="w-full overflow-x-auto overflow-y-hidden bg-white">
		<iframe
			bind:this={iframe}
			title="Email message"
			{srcdoc}
			onload={onLoad}
			sandbox="allow-same-origin allow-popups allow-popups-to-escape-sandbox"
			scrolling="no"
			class="block w-full border-0 bg-white"
			style="min-height: 40px"
		></iframe>
		<!-- Trailing-quote toggle. Lives in the Svelte layer (not injected into the
		     sandboxed doc); clicking flips the injected fold class inside the iframe
		     and re-resizes. Sits on the white iframe surface, so it uses the white
		     card's own muted tones rather than app tokens. -->
		{#if hasFoldableQuote}
			<button
				type="button"
				onclick={toggleQuote}
				aria-label={quotedHidden ? 'Show quoted text' : 'Hide quoted text'}
				aria-expanded={!quotedHidden}
				class="mx-2 mb-2 rounded bg-black/[0.06] px-2 py-0.5 text-xs leading-none text-black/50 transition-colors hover:bg-black/10"
			>
				···
			</button>
		{/if}
	</div>
</div>
