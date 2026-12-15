<script lang="ts">
	// Keyboard shortcuts help dialog (keys-pwa agent). Renders getShortcuts()
	// grouped by scope, opened by `?` (ui.helpOpen). Deduplicates shortcuts that
	// share the same keys+scope+description (e.g. `o` and Enter both "open").
	import { ui } from '#lib/stores/ui.svelte.ts';
	import { getShortcuts, type Shortcut, type ShortcutScope } from '#lib/keyboard.ts';
	import * as Dialog from '#lib/components/ui/dialog/index.ts';

	const SCOPE_LABELS: Record<ShortcutScope, string> = {
		global: 'General',
		list: 'Thread list',
		thread: 'Thread view'
	};
	const SCOPE_ORDER: ShortcutScope[] = ['global', 'list', 'thread'];

	interface Row {
		/** One or more key tokens shown as alternatives (e.g. o / Enter). */
		combos: string[][];
		description: string;
	}

	/** Split a shortcut's `keys` string into displayable key tokens. */
	function tokens(keys: string): string[] {
		// Chords are space-separated ("g i"); Mod+k uses the platform meta symbol.
		if (keys === 'Mod+k') return [isMac ? '⌘' : 'Ctrl', 'K'];
		return keys.split(' ').map(prettyKey);
	}

	function prettyKey(k: string): string {
		if (k === 'Enter') return '↵';
		if (k === ' ') return 'Space';
		return k;
	}

	const isMac =
		typeof navigator !== 'undefined' && /Mac|iP(hone|ad|od)/.test(navigator.platform);

	// Recompute each time the dialog opens; the registry is a plain array whose
	// globals register on first access, so reading it on open is always current.
	let groups = $derived.by<{ scope: ShortcutScope; rows: Row[] }[]>(() => {
		if (!ui.helpOpen) return [];
		const all: Shortcut[] = getShortcuts();
		return SCOPE_ORDER.map((scope) => {
			const inScope = all.filter((s) => s.scope === scope);
			// Group by description so alternative keys collapse onto one row
			// (e.g. "Open selected thread" from both `o` and Enter).
			const byDesc = new Map<string, Row>();
			for (const s of inScope) {
				const existing = byDesc.get(s.description);
				const combo = tokens(s.keys);
				if (existing) {
					if (!existing.combos.some((c) => c.join(' ') === combo.join(' '))) {
						existing.combos.push(combo);
					}
				} else {
					byDesc.set(s.description, { combos: [combo], description: s.description });
				}
			}
			const rows = [...byDesc.values()];
			// Pointer gestures aren't in the shortcut registry — surface shift+click
			// for range selection alongside the list-scope keys.
			if (scope === 'list') {
				rows.push({
					combos: [['⇧', 'Click']],
					description: 'Select a range of rows'
				});
				rows.push({
					combos: [['Right-click'], ['Press and hold']],
					description: 'Row actions menu'
				});
			}
			return { scope, rows };
		}).filter((g) => g.rows.length > 0);
	});
</script>

<Dialog.Root bind:open={ui.helpOpen}>
	<Dialog.Content class="sm:max-w-lg">
		<Dialog.Header>
			<Dialog.Title>Keyboard shortcuts</Dialog.Title>
			<Dialog.Description>
				Press <kbd class="rounded border bg-muted px-1 font-mono text-xs">?</kbd> anytime to
				toggle this list.
			</Dialog.Description>
		</Dialog.Header>

		<div class="max-h-[60vh] space-y-5 overflow-y-auto">
			{#each groups as group (group.scope)}
				<section>
					<h3
						class="mb-2 text-xs font-semibold uppercase tracking-wide text-muted-foreground"
					>
						{SCOPE_LABELS[group.scope]}
					</h3>
					<ul class="space-y-1.5">
						{#each group.rows as row (row.description)}
							<li class="flex items-center justify-between gap-4">
								<span class="text-sm">{row.description}</span>
								<span class="flex shrink-0 items-center gap-1">
									{#each row.combos as combo, ci (ci)}
										{#if ci > 0}
											<span class="px-0.5 text-xs text-muted-foreground">or</span>
										{/if}
										<span class="flex items-center gap-0.5">
											{#each combo as key (key)}
												<kbd
													class="inline-flex h-5 min-w-5 items-center justify-center rounded border border-border bg-muted px-1.5 font-mono text-xs font-medium text-foreground shadow-sm"
												>
													{key}
												</kbd>
											{/each}
										</span>
									{/each}
								</span>
							</li>
						{/each}
					</ul>
				</section>
			{/each}
		</div>
	</Dialog.Content>
</Dialog.Root>
