// Export a thread or one message as a file (PDF, Markdown, HTML, or the
// original mbox/eml) and hand it to the user the way the platform expects:
//   - Android app: write it to the cache dir and open the system share sheet.
//   - Touch browser that can share files: the Web Share sheet.
//   - Otherwise (desktop): an ordinary download.

import { api, ApiError, type DownloadedFile, type ExportFormat } from '#lib/api.ts';
import { isNativeAndroid } from '#lib/native-auth.svelte.ts';
import { toast } from '#lib/toast.ts';

export type ExportKind = 'thread' | 'message';

export interface ExportOption {
	format: ExportFormat;
	label: string;
}

/** Menu entries, in menu order. The original source differs by kind. */
export function exportOptions(kind: ExportKind): ExportOption[] {
	return [
		{ format: 'pdf', label: 'PDF' },
		{ format: 'md', label: 'Markdown' },
		{ format: 'html', label: 'HTML' },
		kind === 'thread'
			? { format: 'mbox', label: 'Original (.mbox)' }
			: { format: 'eml', label: 'Original (.eml)' }
	];
}

const NOUN: Record<ExportFormat, string> = {
	pdf: 'PDF',
	md: 'Markdown',
	html: 'HTML',
	mbox: 'original',
	eml: 'original'
};

/** One export at a time: the menus disable their entries while this is set. */
export const exportState = $state({ busy: false });

/**
 * Fetch the rendered file and deliver it. Errors surface as a toast; success
 * is silent (the share sheet or the browser's download UI is the feedback).
 */
export async function exportMail(
	kind: ExportKind,
	id: string,
	format: ExportFormat,
	title?: string
): Promise<void> {
	if (exportState.busy) return;
	exportState.busy = true;
	const toastId = toast.loading(`Preparing ${NOUN[format]}…`);
	try {
		const file = await api.exportFile(kind, id, format);
		const filename = file.filename || `${kind === 'thread' ? 'conversation' : 'message'}.${format}`;
		toast.dismiss(toastId);
		if (file.base64 !== undefined) await shareNative(file.base64, filename, title);
		else await deliverInBrowser(file, filename, title);
	} catch (error) {
		toast.error(
			error instanceof ApiError
				? error.detail
				: error instanceof Error && error.message
					? `Export failed: ${error.message}`
					: 'Export failed',
			{ id: toastId }
		);
	} finally {
		exportState.busy = false;
	}
}

// ---------- Android app ----------

const EXPORT_DIR = 'exports';
/** Shared files must outlive the share sheet: the target app may read later. */
const KEEP_EXPORTS_MS = 60 * 60 * 1000;

/**
 * A cache filename the share sheet handles well. FileProvider serves it under
 * this display name, and Android infers the MIME type from the URI extension,
 * which fails on a few characters URI encoding leaves alone (! ~ ' *).
 */
function nativeFilename(name: string): string {
	const cleaned = name
		.replace(/['"]/g, '')
		.replace(/[\\/:*?<>|!~\u0000-\u001f]+/g, '_')
		.trim()
		.replace(/^\.+/, '');
	return cleaned || 'export';
}

async function shareNative(base64: string, filename: string, title?: string): Promise<void> {
	// Native-only plugins stay out of the browser bundle's startup path.
	const [{ Filesystem, Directory }, { Share }] = await Promise.all([
		import('@capacitor/filesystem'),
		import('@capacitor/share')
	]);

	const now = Date.now();
	try {
		const { files } = await Filesystem.readdir({ path: EXPORT_DIR, directory: Directory.Cache });
		await Promise.all(
			files
				.filter((f) => now - (f.mtime || 0) > KEEP_EXPORTS_MS)
				.map((f) =>
					Filesystem.rmdir({
						path: `${EXPORT_DIR}/${f.name}`,
						directory: Directory.Cache,
						recursive: true
					}).catch(() => {})
				)
		);
	} catch {
		// No exports directory yet, or cleanup failed: neither blocks this export.
	}

	// A fresh directory per export keeps the server's filename intact without
	// colliding with an earlier export of the same thread.
	const { uri } = await Filesystem.writeFile({
		path: `${EXPORT_DIR}/${now}/${nativeFilename(filename)}`,
		data: base64,
		directory: Directory.Cache,
		recursive: true
	});
	try {
		await Share.share({ files: [uri], title, dialogTitle: 'Export' });
	} catch (error) {
		// Dismissing the share sheet rejects with "Share canceled".
		if (error instanceof Error && /cancel/i.test(error.message)) return;
		throw error;
	}
}

// ---------- Browser ----------

async function deliverInBrowser(
	file: DownloadedFile & { blob: Blob },
	filename: string,
	title?: string
): Promise<void> {
	const touch = typeof matchMedia === 'function' && matchMedia('(pointer: coarse)').matches;
	if (touch && typeof navigator.share === 'function' && !isNativeAndroid) {
		const shared = new File([file.blob], filename, { type: file.contentType });
		const data: ShareData = { files: [shared], ...(title ? { title } : {}) };
		if (navigator.canShare?.(data)) {
			try {
				await navigator.share(data);
				return;
			} catch (error) {
				if (error instanceof DOMException && error.name === 'AbortError') return;
				if (error instanceof DOMException && error.name === 'NotAllowedError') {
					// A slow render outlived the tap's user activation; sharing needs a
					// fresh tap, so offer one instead of falling back to a download.
					toast.success(`${filename} is ready`, {
						duration: 15_000,
						action: {
							label: 'Share',
							onClick: () => {
								void navigator.share(data).catch((e: unknown) => {
									if (e instanceof DOMException && e.name === 'AbortError') return;
									download(file.blob, filename);
								});
							}
						}
					});
					return;
				}
				// Any other share failure: a plain download still gets the file out.
			}
		}
	}
	download(file.blob, filename);
}

function download(blob: Blob, filename: string): void {
	const url = URL.createObjectURL(blob);
	const a = document.createElement('a');
	a.href = url;
	a.download = filename;
	a.rel = 'noopener';
	a.style.display = 'none';
	document.body.appendChild(a);
	a.click();
	a.remove();
	// Revoking synchronously can cancel the download in some browsers.
	setTimeout(() => URL.revokeObjectURL(url), 60_000);
}
