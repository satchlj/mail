import { spawnSync } from 'node:child_process';

const selfHosted =
	process.argv.includes('--self-hosted') || process.env.MOBILE_API_URL === 'runtime';

let apiOrigin = '';
if (!selfHosted) {
	try {
		const url = new URL(process.env.MOBILE_API_URL ?? '');
		if (url.protocol !== 'https:' || url.href !== `${url.origin}/`)
			throw new Error('not an origin');
		apiOrigin = url.origin;
	} catch {
		console.error(
			'Set MOBILE_API_URL=https://mail.example.com for a single-server APK, or pass --self-hosted for a multi-server APK.'
		);
		process.exit(2);
	}
}

function run(command, args, env = process.env) {
	const result = spawnSync(command, args, { env, stdio: 'inherit' });
	if (result.status !== 0) process.exit(result.status ?? 1);
}

// Never the default web/build: the API serves that folder to browsers.
const env = {
	...process.env,
	UNIFIED_MAIL_WEB_BUILD_DIR: process.env.UNIFIED_MAIL_WEB_BUILD_DIR || 'build-android'
};
run('npm', ['run', 'build'], {
	...env,
	VITE_API_BASE_URL: apiOrigin,
	VITE_ANDROID_SELF_HOSTED: selfHosted ? '1' : '0'
});
run('npx', ['cap', 'sync', 'android'], env);

if (process.argv.includes('--run')) run('npx', ['cap', 'run', 'android'], env);
