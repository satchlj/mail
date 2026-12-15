// See https://svelte.dev/docs/kit/types#app.d.ts
// for information about these interfaces
declare global {
	namespace App {
		// interface Error {}
		// interface Locals {}
		// interface PageData {}
		interface PageState {
			/** Known before a list/search result opens a thread; sizes its loading skeleton. */
			threadMessageCount?: number;
		}
		// interface Platform {}
	}
}

export {};
