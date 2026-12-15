// Layout vs interaction, kept deliberately separate.
//
// WIDTH picks the layout: below Tailwind's `md` (768px) the list renders the
// stacked three-line rows and the narrow bulk-selection UI (select mode, the
// floating action pill). INPUT CAPABILITY picks the interaction: a fine pointer
// that can hover gets the hover toolbar and right-click menu at any width,
// while touch/pen pointers get swipe gestures at any width (gated per event via
// PointerEvent.pointerType). A half-width tiling window driven by a mouse is
// therefore a narrow layout with desktop interactions, not a phone.

/** Mirrors Tailwind's `max-md` breakpoint (the stacked-row layout). */
export const STACKED_LAYOUT_QUERY = '(max-width: 767px)';

/** Mirrors the `mouse:` custom variant in app.css. */
export const FINE_POINTER_QUERY = '(hover: hover) and (pointer: fine)';

function matches(query: string): boolean {
	return typeof window !== 'undefined' && window.matchMedia(query).matches;
}

/**
 * The list is showing its narrow layout, whose only bulk UI is select mode
 * (the desktop checkbox toolbar is hidden there). Layout question → width.
 */
export function isStackedLayout(): boolean {
	return matches(STACKED_LAYOUT_QUERY);
}

/** The primary pointer can hover precisely (mouse / trackpad). */
export function hasFinePointer(): boolean {
	return matches(FINE_POINTER_QUERY);
}
