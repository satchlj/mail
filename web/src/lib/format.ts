// Client-side formatting helpers. Used across list, thread, compose.

const rtf = new Intl.RelativeTimeFormat(undefined, { numeric: 'auto' });

const DIVISIONS: { amount: number; unit: Intl.RelativeTimeFormatUnit }[] = [
	{ amount: 60, unit: 'second' },
	{ amount: 60, unit: 'minute' },
	{ amount: 24, unit: 'hour' },
	{ amount: 7, unit: 'day' },
	{ amount: 4.34524, unit: 'week' },
	{ amount: 12, unit: 'month' },
	{ amount: Number.POSITIVE_INFINITY, unit: 'year' }
];

/**
 * Human relative time from an epoch (seconds). e.g. "3 hours ago", "just now",
 * "in 2 days". Prefer server-provided `date_relative` where available; this is
 * for message dates and any client-side recompute.
 */
export function relativeTime(epochSeconds: number): string {
	if (!epochSeconds || !Number.isFinite(epochSeconds)) return '';
	let duration = epochSeconds - Date.now() / 1000; // negative = past
	if (Math.abs(duration) < 45) return 'just now';
	for (const division of DIVISIONS) {
		if (Math.abs(duration) < division.amount) {
			return rtf.format(Math.round(duration), division.unit);
		}
		duration /= division.amount;
	}
	return rtf.format(Math.round(duration), 'year');
}

/** Same local calendar day as `now`. */
function isSameLocalDay(d: Date, now: Date): boolean {
	return (
		d.getFullYear() === now.getFullYear() &&
		d.getMonth() === now.getMonth() &&
		d.getDate() === now.getDate()
	);
}

/**
 * Compact timestamp for thread lists and collapsed message rows:
 * "7:25 PM" when sent today, "Dec 14" earlier this year, "Dec 14, 2025" older.
 */
export function listTime(epochSeconds: number, now: Date = new Date()): string {
	if (!epochSeconds || !Number.isFinite(epochSeconds)) return '';
	const d = new Date(epochSeconds * 1000);
	if (isSameLocalDay(d, now)) {
		return d.toLocaleTimeString(undefined, { hour: 'numeric', minute: '2-digit' });
	}
	return shortDate(epochSeconds, now);
}

/**
 * Readable timestamp for expanded message headers — always includes time of day:
 * "7:25 PM" when sent today, "Dec 14, 7:25 PM" earlier this year,
 * "Dec 14, 2025, 7:25 PM" for earlier years.
 */
export function messageTime(epochSeconds: number, now: Date = new Date()): string {
	if (!epochSeconds || !Number.isFinite(epochSeconds)) return '';
	const d = new Date(epochSeconds * 1000);
	const time = d.toLocaleTimeString(undefined, { hour: 'numeric', minute: '2-digit' });
	if (isSameLocalDay(d, now)) return time;
	return `${shortDate(epochSeconds, now)}, ${time}`;
}

/** Absolute short date for message headers, e.g. "Jul 4" or "Jul 4, 2025". */
export function shortDate(epochSeconds: number, now: Date = new Date()): string {
	if (!epochSeconds || !Number.isFinite(epochSeconds)) return '';
	const d = new Date(epochSeconds * 1000);
	const sameYear = d.getFullYear() === now.getFullYear();
	return d.toLocaleDateString(undefined, {
		month: 'short',
		day: 'numeric',
		...(sameYear ? {} : { year: 'numeric' })
	});
}

/** Full local date+time for title/hover tooltips. */
export function fullDate(epochSeconds: number): string {
	if (!epochSeconds || !Number.isFinite(epochSeconds)) return '';
	return new Date(epochSeconds * 1000).toLocaleString(undefined, {
		weekday: 'short',
		year: 'numeric',
		month: 'short',
		day: 'numeric',
		hour: 'numeric',
		minute: '2-digit'
	});
}

/** Whole calendar days from today to `d` (negative = past). DST-safe. */
function calendarDaysFromToday(d: Date): number {
	const start = (x: Date) => new Date(x.getFullYear(), x.getMonth(), x.getDate()).getTime();
	return Math.round((start(d) - start(new Date())) / 86_400_000);
}

/**
 * A snooze wake-up time, phrased relative to today: "4:30 PM" (today),
 * "Sat 8:00 AM" (within the coming week), "Oct 28, 8:00 AM" (later).
 * `compact` fits a row's time slot: whole hours drop ":00" ("Sat 8 AM") and
 * dates beyond the coming week drop the time ("Oct 28").
 */
export function wakeTime(epochSeconds: number, opts: { compact?: boolean } = {}): string {
	if (!epochSeconds || !Number.isFinite(epochSeconds)) return '';
	const d = new Date(epochSeconds * 1000);
	const time = d.toLocaleTimeString(undefined, {
		hour: 'numeric',
		...(opts.compact && d.getMinutes() === 0 ? {} : { minute: '2-digit' })
	});
	const days = calendarDaysFromToday(d);
	if (days === 0) return time;
	if (days > 0 && days < 7) {
		return `${d.toLocaleDateString(undefined, { weekday: 'short' })} ${time}`;
	}
	const date = d.toLocaleDateString(undefined, {
		month: 'short',
		day: 'numeric',
		...(d.getFullYear() === new Date().getFullYear() ? {} : { year: 'numeric' })
	});
	return opts.compact ? date : `${date}, ${time}`;
}

const SIZE_UNITS = ['B', 'KB', 'MB', 'GB', 'TB'];

/** Byte count → compact human string, e.g. "12.4 KB". Null/0-safe. */
export function formatSize(bytes: number | null | undefined): string {
	if (bytes == null || !Number.isFinite(bytes) || bytes < 0) return '';
	if (bytes < 1) return '0 B';
	const i = Math.min(SIZE_UNITS.length - 1, Math.floor(Math.log(bytes) / Math.log(1024)));
	const value = bytes / Math.pow(1024, i);
	const rounded = i === 0 ? value : Math.round(value * 10) / 10;
	return `${rounded} ${SIZE_UNITS[i]}`;
}

/**
 * Parse a single RFC-5322-ish address into name + email.
 * Handles: `Name <a@b.com>`, `"Name" <a@b.com>`, `a@b.com`, `<a@b.com>`.
 * When there's no display name, `name` falls back to the email.
 */
export function parseAddress(raw: string | null | undefined): { name: string; email: string } {
	if (!raw) return { name: '', email: '' };
	const s = raw.trim();
	const angle = s.match(/^(.*?)<([^>]+)>\s*$/);
	if (angle) {
		let name = angle[1].trim().replace(/^["']|["']$/g, '').trim();
		const email = angle[2].trim();
		if (!name) name = email;
		return { name, email };
	}
	// Bare address (or garbage). If it looks like an email, use it for both.
	if (/@/.test(s)) {
		const email = s.replace(/^["']|["']$/g, '').trim();
		return { name: email, email };
	}
	return { name: s, email: '' };
}

/** Parse a comma-separated address header into individual parsed addresses. */
export function parseAddressList(
	raw: string | null | undefined
): { name: string; email: string }[] {
	if (!raw) return [];
	return splitAddresses(raw)
		.map((a) => parseAddress(a))
		.filter((a) => a.name || a.email);
}

/**
 * Split an address header on commas that aren't inside quotes or angle
 * brackets. e.g. `"Doe, Jane" <j@x>, bob@y` → two entries.
 */
export function splitAddresses(raw: string): string[] {
	const out: string[] = [];
	let cur = '';
	let inQuote = false;
	let inAngle = false;
	for (const ch of raw) {
		if (ch === '"') inQuote = !inQuote;
		else if (ch === '<') inAngle = true;
		else if (ch === '>') inAngle = false;
		if (ch === ',' && !inQuote && !inAngle) {
			if (cur.trim()) out.push(cur.trim());
			cur = '';
			continue;
		}
		cur += ch;
	}
	if (cur.trim()) out.push(cur.trim());
	return out;
}
