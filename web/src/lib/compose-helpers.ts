import { parseAddressList } from '#lib/format.ts';

/** Strip a leading Re:/Fwd: (case-insensitive) so prefixes don't stack. */
export function stripPrefix(subj: string, prefix: RegExp): string {
	let s = subj ?? '';
	while (prefix.test(s)) s = s.replace(prefix, '').trimStart();
	return s.trim();
}

/** Quote body_text with "> " per line (blank lines get a bare ">"). */
export function quoteText(text: string): string {
	return text
		.split('\n')
		.map((line) => (line.length ? `> ${line}` : '>'))
		.join('\n');
}

/** Join parsed addresses back into a comma-separated header value. */
export function joinAddresses(list: { name: string; email: string }[]): string {
	return list
		.map((a) => {
			if (!a.name || a.name === a.email) return a.email;
			const escaped = a.name.replace(/\\/g, '\\\\').replace(/"/g, '\\"');
			const name = /[(),:;<>@\[\]"]/u.test(a.name) ? `"${escaped}"` : a.name;
			return `${name} <${a.email}>`;
		})
		.filter(Boolean)
		.join(', ');
}

/** Dedupe parsed addresses by lowercased email, dropping own + empty. */
export function collectRecipients(
	raws: (string | null | undefined)[],
	ownAddresses: Set<string>
): { name: string; email: string }[] {
	const seen = new Set<string>();
	const out: { name: string; email: string }[] = [];
	for (const raw of raws) {
		for (const addr of parseAddressList(raw)) {
			const key = addr.email.toLowerCase();
			if (!key || ownAddresses.has(key) || seen.has(key)) continue;
			seen.add(key);
			out.push(addr);
		}
	}
	return out;
}
