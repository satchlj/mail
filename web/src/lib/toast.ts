import { toast as sonnerToast, type ExternalToast } from 'svelte-sonner';

/**
 * App-wide notification policy. The UI already shows that an action worked
 * (the row leaves, the flag lights), so success is silent: a confirmation
 * appears only when it carries an action, which in practice means Undo.
 * Errors keep Sonner's normal duration unless a caller requests more time.
 */
export const toast = {
	success(message: string, options: ExternalToast = {}) {
		if (!options.action) return undefined;
		return sonnerToast.success(message, { ...options, duration: options.duration ?? 5_000 });
	},
	error(message: string, options: ExternalToast = {}) {
		return sonnerToast.error(message, options);
	},
	loading(message: string, options: ExternalToast = {}) {
		return sonnerToast.loading(message, options);
	},
	dismiss(id?: string | number) {
		return sonnerToast.dismiss(id);
	}
};
