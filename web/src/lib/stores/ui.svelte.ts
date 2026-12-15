// Ephemeral UI state shared across components (not persisted, not in URL).
// Runes-based reactive singleton — import `ui` and read/write fields directly.

import { SvelteSet } from 'svelte/reactivity';

class UiStore {
	/** Mobile sidebar Sheet open state. */
	sidebarOpen = $state(false);
	/** Keyboard cursor index into the current thread list (j/k navigation). */
	selectedIndex = $state(-1);
	/** Keyboard-help dialog open state (toggled by `?`). */
	helpOpen = $state(false);
	/** Search command dialog open state (toggled by `/` or Cmd/Ctrl+K). */
	searchOpen = $state(false);
	/**
	 * Which face of the search dialog is showing: the raw notmuch omnibar
	 * (`query`) or the field-based filter builder (`builder`). The header's
	 * sliders-horizontal icon opens the dialog straight into `builder`; the
	 * dialog resets this to `query` on close.
	 */
	searchMode = $state<'query' | 'builder'>('query');

	// ---- bulk selection (desktop checkboxes; mobile highlight + action pill) ----
	/** Thread ids currently checked for a bulk action. Reactive (SvelteSet). */
	selected = new SvelteSet<string>();
	/** Row index of the last checkbox interaction, for shift+click ranges. */
	lastSelectedIndex = $state<number | null>(null);
	/**
	 * Mobile-only bulk-select mode. A left swipe enters it and selects that row;
	 * subsequent taps toggle row highlights instead of opening threads. Desktop
	 * ignores this and keeps its checkbox-driven selection. Cleared alongside
	 * selection.
	 */
	selectMode = $state(false);

	/** Toggle a single thread's membership in the selection. */
	toggleSelected(id: string): void {
		if (this.selected.has(id)) this.selected.delete(id);
		else this.selected.add(id);
	}

	/** Clear the selection but STAY in select mode (while a bulk action is in
	 * flight, after a failed action, or after deselect-all). Implicitly leaving
	 * select mode during ordinary row interaction causes accidental thread opens;
	 * only exitSelectMode() leaves it. */
	clearSelected(): void {
		this.selected.clear();
		this.lastSelectedIndex = null;
	}

	/** Explicitly leave select mode (bulk-bar X, successful mobile bulk action,
	 * Escape, view change, or the Select toggle) and drop the selection with it. */
	exitSelectMode(): void {
		this.clearSelected();
		this.selectMode = false;
	}
}

export const ui = new UiStore();
