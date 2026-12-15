import adapter from '@sveltejs/adapter-static';
import { sveltekit } from '@sveltejs/kit/vite';
import tailwindcss from '@tailwindcss/vite';
import { defineConfig } from 'vite';

export default defineConfig({
	plugins: [
		tailwindcss(),
		sveltekit({
			compilerOptions: {
				// Force runes mode for the project, except for libraries. Can be removed in svelte 6.
				runes: ({ filename }) =>
					filename.split(/[/\\]/).includes('node_modules') ? undefined : true
			},

			adapter: adapter({
				fallback: 'index.html',
				pages: process.env.UNIFIED_MAIL_WEB_BUILD_DIR || 'build',
				assets: process.env.UNIFIED_MAIL_WEB_BUILD_DIR || 'build'
			})
		})
	],
	server: {
		proxy: {
			'/api': 'http://127.0.0.1:8377'
		}
	}
});
