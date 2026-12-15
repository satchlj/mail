// Snooze: archive now, back in the inbox later. Server-side a snooze IS an
// archive plus a wake-up record (the sync daemon moves the mail back at the
// chosen time), so every surface reuses archive's optimistic transaction
// (mail.applyArchive / settleArchive / revertArchive). This module holds the
// bits they share: the picker's preset times and the success toast's Undo.

import { api, ApiError } from '#lib/api.ts';
import { wakeTime } from '#lib/format.ts';
import { mail, type ArchivePatch } from '#lib/stores/mail.svelte.ts';
import { toast } from '#lib/toast.ts';

export interface SnoozeOption {
	id: 'later' | 'tomorrow' | 'weekend' | 'next-week';
	label: string;
	/** Wake-up time, epoch seconds. */
	until: number;
}

/** 8:00 AM local, `days` calendar days after `base`. */
function morning(base: Date, days: number): number {
	const d = new Date(base);
	d.setDate(d.getDate() + days);
	d.setHours(8, 0, 0, 0);
	return Math.floor(d.getTime() / 1000);
}

/**
 * The picker's preset times, resolved against `now` (local time). "In 3 hours"
 * is always offered — it reads correctly even late at night, where a "Later
 * today" would have to disappear. "This weekend" is hidden on the weekend
 * itself; "Next week" is the coming Monday (tomorrow, on a Sunday).
 */
export function snoozeOptions(now: Date = new Date()): SnoozeOption[] {
	const day = now.getDay(); // 0 = Sunday … 6 = Saturday
	const options: SnoozeOption[] = [
		{
			id: 'later',
			label: 'In 3 hours',
			until: Math.floor(now.getTime() / 60_000) * 60 + 3 * 3600
		},
		{ id: 'tomorrow', label: 'Tomorrow', until: morning(now, 1) }
	];
	if (day !== 0 && day !== 6) {
		options.push({ id: 'weekend', label: 'This weekend', until: morning(now, 6 - day) });
	}
	options.push({ id: 'next-week', label: 'Next week', until: morning(now, (8 - day) % 7 || 7) });
	return options;
}

type SnoozeTarget = { ids?: string[]; threads?: string[] };

/**
 * Confirm a successful snooze ("Snoozed until Sat 8:00 AM", or "Snoozed 3
 * threads until …") with an Undo. `affected` is what applyArchive returned,
 * so Undo can put the rows back; `target` is what was snoozed. Any archive
 * move cancels a snooze server-side, so Undo is simply an un-archive.
 */
export function snoozedToast(affected: ArchivePatch[], until: number, target: SnoozeTarget, count = 1) {
	const when = wakeTime(until);
	toast.success(count === 1 ? `Snoozed until ${when}` : `Snoozed ${count} threads until ${when}`, {
		action: { label: 'Undo', onClick: () => void undoSnooze(affected, target) }
	});
}

async function undoSnooze(affected: ArchivePatch[], target: SnoozeTarget) {
	const ids = affected.map((a) => a.thread.thread);
	mail.restoreUnsnoozed(affected);
	try {
		await api.unarchive(target);
	} catch (e) {
		toast.error('Failed to undo', {
			description: e instanceof ApiError ? e.detail : undefined
		});
	} finally {
		mail.settleArchive(ids);
	}
	// Reconcile with the server either way (on failure the rows are still snoozed).
	void mail.refresh({ silent: true });
	void mail.refreshUnreadCounts();
}
