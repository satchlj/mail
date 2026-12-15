// Trailing-quote detection for plaintext email bodies (top-posting).
//
// When a reply is top-posted, everything below the fresh reply is quoted
// content from the earlier thread — usually an attribution line ("On … wrote:")
// followed by `>`-quoted lines and/or a signature. We fold that tail behind a
// Gmail-style "···" toggle. If the sender INTERLEAVED (fresh text appears after
// quoted text), we fold nothing — there's no single trailing block to hide.
//
// These are pure, unit-testable helpers; MessageCard consumes splitTrailingQuote.

/** A line is a quote line when it begins with one or more `>` markers (after
 *  optional leading whitespace). Mirrors MessageCard's toLines() quote check. */
function isQuoteLine(line: string): boolean {
	return /^\s*>/.test(line);
}

/** Attribution lines that legitimately sit ABOVE a quoted block and should be
 *  folded with it: Gmail/Apple "On … wrote:", Outlook "-----Original Message-----",
 *  and mail-header lines ("From:", "Sent:", "To:", "Subject:", "Date:") that some
 *  clients emit as a block before the quotes. */
function isAttributionLine(line: string): boolean {
	const t = line.trim();
	if (/^On\b.*\b(wrote|writes):?\s*$/.test(t)) return true;
	if (/^-{2,}\s*Original Message\s*-{2,}$/i.test(t)) return true;
	if (/^(From|Sent|To|Cc|Subject|Date|Reply-To):\s?/i.test(t)) return true;
	return false;
}

/** The standard "-- " signature delimiter (trailing space is significant, but
 *  many clients trim it, so accept a bare "--" line too). */
function isSignatureDelimiter(line: string): boolean {
	return line === '-- ' || line.trim() === '--';
}

/** Substantive = a fresh (non-quoted) line that carries real content: non-blank,
 *  not an attribution line, not the signature delimiter. Its presence AFTER the
 *  first quote line means the message interleaves and must not be folded. */
function isSubstantive(line: string): boolean {
	if (line.trim() === '') return false;
	if (isQuoteLine(line)) return false;
	if (isAttributionLine(line)) return false;
	if (isSignatureDelimiter(line)) return false;
	return true;
}

/**
 * Split a plaintext body into its fresh `main` and a foldable trailing `quoted`
 * block, or return null when there's nothing to fold.
 *
 * Rule: find the FIRST quote line. If EVERY line from there to the end is a
 * quote / blank / attribution / signature line (i.e. no substantive fresh text
 * follows the quotes), the tail is a clean top-posted quote — fold from that
 * first quote line, pulling in a single attribution line directly above it if
 * present. Otherwise (any substantive unquoted text after the first quote line)
 * the message interleaves and we fold nothing.
 *
 * The fold is only valid when (a) it contains at least one quote line and
 * (b) at least one non-blank non-quote line sits ABOVE it — we never fold an
 * all-quotes message (there'd be no visible content left).
 */
export function splitTrailingQuote(text: string): { main: string; quoted: string } | null {
	const lines = text.split('\n');

	// First quote line anchors the candidate trailing block.
	const firstQuote = lines.findIndex(isQuoteLine);
	if (firstQuote === -1) return null;

	// Interleaving guard: no substantive fresh line may appear after the quotes
	// begin. (An attribution/blank/signature line between quotes is fine.)
	for (let i = firstQuote + 1; i < lines.length; i++) {
		if (isSubstantive(lines[i])) return null;
	}

	// Pull in a single attribution line immediately above the first quote,
	// skipping blank lines between the attribution and the quotes.
	let foldStart = firstQuote;
	let probe = firstQuote - 1;
	while (probe >= 0 && lines[probe].trim() === '') probe--;
	if (probe >= 0 && isAttributionLine(lines[probe])) {
		// Multi-line header attribution (From:/Sent:/…): pull the whole run.
		while (probe >= 0 && isAttributionLine(lines[probe])) probe--;
		foldStart = probe + 1;
	}

	// (b) There must be a substantive line left in the main part above the fold.
	let hasMain = false;
	for (let i = 0; i < foldStart; i++) {
		if (isSubstantive(lines[i])) {
			hasMain = true;
			break;
		}
	}
	if (!hasMain) return null;

	// Trim trailing blank lines off the main part for a tidy seam.
	let mainEnd = foldStart;
	while (mainEnd > 0 && lines[mainEnd - 1].trim() === '') mainEnd--;

	const main = lines.slice(0, mainEnd).join('\n');
	const quoted = lines.slice(foldStart).join('\n');
	return { main, quoted };
}

/**
 * Text worth carrying into a new reply.
 *
 * A selected message may already contain the quote chain from every message
 * before it. Thread-aware clients do not need us to reproduce that history
 * again: quote only the selected message's fresh, top-posted content. Messages
 * without a clean trailing quote (including interleaved replies) are preserved
 * in full so we never silently discard meaningful text.
 */
export function replyQuoteText(text: string): string {
	return splitTrailingQuote(text)?.main ?? text;
}
