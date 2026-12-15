// Keyboard dispatch — full implementation (keys-pwa agent).
//
// Implements the FROZEN exported API (registerShortcuts / getShortcuts /
// onListAction / onThreadAction / emitListAction / emitThreadAction /
// handleKeydown + the Shortcut/ListAction/ThreadAction types). Downstream
// agents (layout binds handleKeydown to svelte:window; list/thread pages
// subscribe to the action buses) code against these — signatures are unchanged.
//
// Behavior:
//   - Global shortcut set is registered here at init (c, /, Cmd/Ctrl+K, ? and
//     the `g <folder>` chords), independent of any page.
//   - Chord sequences (`g i`, `g u`, ...) with a 500ms window between keys.
//   - Events are ignored while typing in input/textarea/select/contenteditable
//     or while a dialog is open, EXCEPT Escape (which closes overlays / blurs).
//   - Single-key and modifier (Cmd/Ctrl+K) shortcuts dispatch against the
//     registry, scoped to global/list/thread; list & thread scope keys emit on
//     the action buses so the list rows / thread page can react.

import { goto } from '$app/navigation';
import { mail } from '#lib/stores/mail.svelte.ts';
import { ui } from '#lib/stores/ui.svelte.ts';
import type { Folder } from '#lib/types.ts';

export type ShortcutScope = 'global' | 'list' | 'thread';

export interface Shortcut {
	keys: string;
	description: string;
	scope: ShortcutScope;
	handler: () => void;
}

export type ListAction =
	| 'open'
	| 'archive'
	| 'snooze'
	| 'delete'
	| 'toggleRead'
	| 'toggleFlag'
	| 'toggleSelect'
	| 'spam';
export type ThreadAction =
	| 'open'
	| 'archive'
	| 'snooze'
	| 'delete'
	| 'toggleRead'
	| 'toggleFlag'
	| 'reply'
	| 'replyAll'
	| 'forward'
	| 'spam';

const shortcuts: Shortcut[] = [];
const listActionSubs = new Set<(action: ListAction) => void>();
const threadActionSubs = new Set<(action: ThreadAction) => void>();

// ---- chord state -----------------------------------------------------------

/** How long (ms) after a prefix key we still accept the second chord key. */
const CHORD_WINDOW_MS = 500;
/** The pending chord prefix (e.g. 'g'), or null when no chord is in flight. */
let chordPrefix: string | null = null;
let chordTimer: ReturnType<typeof setTimeout> | null = null;

function clearChord(): void {
	chordPrefix = null;
	if (chordTimer) {
		clearTimeout(chordTimer);
		chordTimer = null;
	}
}

function beginChord(prefix: string): void {
	chordPrefix = prefix;
	if (chordTimer) clearTimeout(chordTimer);
	chordTimer = setTimeout(() => {
		chordPrefix = null;
		chordTimer = null;
	}, CHORD_WINDOW_MS);
}

// ---- registry ---------------------------------------------------------------

/** Register a batch of shortcuts; returns an unregister function. */
export function registerShortcuts(toAdd: Shortcut[]): () => void {
	shortcuts.push(...toAdd);
	return () => {
		for (const s of toAdd) {
			const i = shortcuts.indexOf(s);
			if (i !== -1) shortcuts.splice(i, 1);
		}
	};
}

/** All currently registered shortcuts (KeyboardHelp renders these). */
export function getShortcuts(): Shortcut[] {
	ensureGlobalsRegistered();
	return shortcuts.slice();
}

// ---- action buses -----------------------------------------------------------

/** Subscribe to list-scope actions (list agent's rows). Returns unsubscribe. */
export function onListAction(cb: (action: ListAction) => void): () => void {
	listActionSubs.add(cb);
	return () => listActionSubs.delete(cb);
}

/** Subscribe to thread-scope actions (thread page). Returns unsubscribe. */
export function onThreadAction(cb: (action: ThreadAction) => void): () => void {
	threadActionSubs.add(cb);
	return () => threadActionSubs.delete(cb);
}

/** Emit a list action to subscribers (used by dispatch + programmatic calls). */
export function emitListAction(action: ListAction): void {
	for (const cb of listActionSubs) cb(action);
}

/** Emit a thread action to subscribers. */
export function emitThreadAction(action: ThreadAction): void {
	for (const cb of threadActionSubs) cb(action);
}

// ---- global shortcut set ----------------------------------------------------
//
// Registered once, lazily, on the first keydown (or first getShortcuts call).
// Keeps keyboard.ts self-contained per SPEC — the global set does not depend on
// any page being mounted. List/thread scope shortcuts are registered here too
// so they always appear in the help dialog and drive the action buses; the
// pages that own the visual response subscribe via onListAction/onThreadAction.

let globalsRegistered = false;

function goFolder(folder: Folder): void {
	mail.setView({ folder });
	void goto('/');
}

function ensureGlobalsRegistered(): void {
	if (globalsRegistered) return;
	globalsRegistered = true;

	registerShortcuts([
		// --- global ---
		{ keys: 'c', description: 'Compose new message', scope: 'global', handler: () => void goto('/compose') },
		{ keys: '/', description: 'Search', scope: 'global', handler: () => (ui.searchOpen = true) },
		{ keys: 'Mod+k', description: 'Search', scope: 'global', handler: () => (ui.searchOpen = true) },
		{ keys: '?', description: 'Toggle this help', scope: 'global', handler: () => (ui.helpOpen = !ui.helpOpen) },
		{ keys: 'g i', description: 'Go to Inbox', scope: 'global', handler: () => goFolder('inbox') },
		{ keys: 'g u', description: 'Go to Unread', scope: 'global', handler: () => goFolder('unread') },
		{ keys: 'g f', description: 'Go to Flagged', scope: 'global', handler: () => goFolder('flagged') },
		{ keys: 'g s', description: 'Go to Sent', scope: 'global', handler: () => goFolder('sent') },
		{ keys: 'g a', description: 'Go to All mail', scope: 'global', handler: () => goFolder('all') },

		// --- list scope (rows react via ui.selectedIndex / action bus) ---
		{ keys: 'j', description: 'Next thread', scope: 'list', handler: () => moveCursor(1) },
		{ keys: 'k', description: 'Previous thread', scope: 'list', handler: () => moveCursor(-1) },
		{ keys: 'o', description: 'Open selected thread', scope: 'list', handler: () => emitListAction('open') },
		{ keys: 'Enter', description: 'Open selected thread', scope: 'list', handler: () => emitListAction('open') },
		{ keys: 'x', description: 'Select / deselect row', scope: 'list', handler: () => emitListAction('toggleSelect') },
		{ keys: 'e', description: 'Archive (selection or row)', scope: 'list', handler: () => emitListAction('archive') },
		{ keys: 'b', description: 'Snooze (selection or row)', scope: 'list', handler: () => emitListAction('snooze') },
		{ keys: '#', description: 'Delete (selection or row)', scope: 'list', handler: () => emitListAction('delete') },
		{ keys: 'm', description: 'Toggle read (selection or row)', scope: 'list', handler: () => emitListAction('toggleRead') },
		{ keys: 's', description: 'Toggle flag (selection or row)', scope: 'list', handler: () => emitListAction('toggleFlag') },
		{ keys: '!', description: 'Report spam / not spam (selection or row)', scope: 'list', handler: () => emitListAction('spam') },

		// --- thread scope ---
		{ keys: 'u', description: 'Back to list', scope: 'thread', handler: () => emitThreadAction('open') },
		{ keys: 'e', description: 'Archive thread', scope: 'thread', handler: () => emitThreadAction('archive') },
		{ keys: 'b', description: 'Snooze thread', scope: 'thread', handler: () => emitThreadAction('snooze') },
		{ keys: '#', description: 'Delete thread', scope: 'thread', handler: () => emitThreadAction('delete') },
		{ keys: 'm', description: 'Toggle read/unread', scope: 'thread', handler: () => emitThreadAction('toggleRead') },
		{ keys: 's', description: 'Toggle flag', scope: 'thread', handler: () => emitThreadAction('toggleFlag') },
		{ keys: '!', description: 'Report spam / not spam', scope: 'thread', handler: () => emitThreadAction('spam') },
		{ keys: 'r', description: 'Reply', scope: 'thread', handler: () => emitThreadAction('reply') },
		{ keys: 'a', description: 'Reply all', scope: 'thread', handler: () => emitThreadAction('replyAll') },
		{ keys: 'f', description: 'Forward', scope: 'thread', handler: () => emitThreadAction('forward') }
	]);
}

/** Move the list keyboard cursor, clamped to the current thread count. */
function moveCursor(delta: number): void {
	const count = mail.threads.length;
	if (count === 0) {
		ui.selectedIndex = -1;
		return;
	}
	const current = ui.selectedIndex < 0 ? (delta > 0 ? -1 : count) : ui.selectedIndex;
	ui.selectedIndex = Math.max(0, Math.min(count - 1, current + delta));
}

// ---- dispatch helpers -------------------------------------------------------

function isTypingTarget(el: EventTarget | null): boolean {
	if (!(el instanceof HTMLElement)) return false;
	const tag = el.tagName;
	return tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT' || el.isContentEditable;
}

function aDialogIsOpen(): boolean {
	if (ui.helpOpen || ui.searchOpen) return true;
	// bits-ui marks open overlays with data-state="open".
	if (typeof document !== 'undefined') {
		return !!document.querySelector(
			'[role="dialog"][data-state="open"], [data-state="open"][role="alertdialog"]'
		);
	}
	return false;
}

/** Which scope is active based on the current route. */
function currentScope(): 'list' | 'thread' | null {
	if (typeof location === 'undefined') return null;
	const path = location.pathname;
	if (path.startsWith('/thread/')) return 'thread';
	if (path === '/' || path === '') return 'list';
	return null;
}

/**
 * Find the best shortcut for a resolved key token. Prefers a shortcut in the
 * active page scope over a global one when both share the same key (e.g. `e`).
 */
function findShortcut(token: string): Shortcut | undefined {
	const scope = currentScope();
	const matches = shortcuts.filter((s) => s.keys === token);
	if (matches.length === 0) return undefined;
	if (scope) {
		const scoped = matches.find((s) => s.scope === scope);
		if (scoped) return scoped;
	}
	return matches.find((s) => s.scope === 'global') ?? matches[0];
}

/**
 * Global keydown handler — the layout binds this to `svelte:window`.
 * Handles Escape first (always), then chord sequences, then single-key /
 * modifier shortcuts scoped to the current route.
 */
export function handleKeydown(e: KeyboardEvent): void {
	ensureGlobalsRegistered();

	// Escape always works, even while typing or in a dialog.
	if (e.key === 'Escape') {
		clearChord();
		if (ui.searchOpen) {
			ui.searchOpen = false;
			return;
		}
		if (ui.helpOpen) {
			ui.helpOpen = false;
			return;
		}
		// A bits-ui overlay (popover, menu, dialog) already consumed this Escape
		// to close itself (its document listener runs before this window one).
		// Don't also treat it as "back to list" / "clear selection".
		if (e.defaultPrevented) return;
		if (isTypingTarget(e.target) && e.target instanceof HTMLElement) {
			e.target.blur();
			return;
		}
		// In the list, Escape clears an active bulk selection before anything else.
		if (currentScope() === 'list' && (ui.selected.size > 0 || ui.selectMode)) {
			ui.exitSelectMode();
			return;
		}
		// On a thread page, Escape returns to the list (matches `u`).
		if (currentScope() === 'thread') {
			emitThreadAction('open');
		}
		return;
	}

	// Cmd/Ctrl+K is the one modifier combo we accept; everything else with a
	// modifier is left to the browser / other handlers.
	if (e.metaKey || e.ctrlKey) {
		if ((e.key === 'k' || e.key === 'K') && !e.altKey) {
			// Allow even while typing so search is always reachable.
			if (aDialogIsOpen() && !ui.searchOpen) return;
			e.preventDefault();
			const match = findShortcut('Mod+k');
			match?.handler();
		}
		return;
	}
	if (e.altKey) return;

	// From here on, ignore keys while typing or with a dialog open.
	if (isTypingTarget(e.target)) {
		clearChord();
		return;
	}
	if (aDialogIsOpen()) {
		clearChord();
		return;
	}

	const key = e.key;
	// Ignore lone modifier presses and non-character navigation we don't map.
	if (key === 'Shift' || key === 'Control' || key === 'Meta' || key === 'Alt') return;

	// --- chord continuation: a prefix is pending, this is the second key. ---
	if (chordPrefix) {
		const token = `${chordPrefix} ${key}`;
		clearChord();
		const match = findShortcut(token);
		if (match) {
			e.preventDefault();
			match.handler();
		}
		return;
	}

	// --- chord prefix start: `g` begins a `g <x>` sequence. ---
	if (key === 'g' && shortcuts.some((s) => s.keys.startsWith('g '))) {
		e.preventDefault();
		beginChord('g');
		return;
	}

	// --- plain single-key dispatch (scope-aware). ---
	const match = findShortcut(key);
	if (match) {
		e.preventDefault();
		match.handler();
	}
}
