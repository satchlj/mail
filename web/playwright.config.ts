import { defineConfig, devices } from '@playwright/test';
import { fileURLToPath } from 'node:url';
import path from 'node:path';

// This checkout's web/ dir. Python's venv normally lives only in the main
// checkout, while source, config, Go builds, and the frontend build come from
// this checkout. The default remains the Python backend on scratch port 8391.
const webDir = path.dirname(fileURLToPath(import.meta.url));
const worktreeRoot = path.resolve(webDir, '..');
const inWorktree = worktreeRoot.includes(`${path.sep}.claude${path.sep}worktrees${path.sep}`);
const mainRoot = inWorktree ? path.resolve(worktreeRoot, '..', '..', '..') : worktreeRoot;

const backend = process.env.UNIFIED_MAIL_E2E_BACKEND ?? 'python';
if (backend !== 'python' && backend !== 'go') {
	throw new Error(
		`UNIFIED_MAIL_E2E_BACKEND must be "python" or "go", got ${JSON.stringify(backend)}`
	);
}

const portText = process.env.UNIFIED_MAIL_E2E_PORT ?? (backend === 'go' ? '8392' : '8391');
const port = Number(portText);
if (!Number.isInteger(port) || port < 1 || port > 65535) {
	throw new Error(`UNIFIED_MAIL_E2E_PORT must be a valid TCP port, got ${JSON.stringify(portText)}`);
}
// E2E backends always bind loopback. Do not expose a live-mail test server or
// redirect this suite at an externally managed/production origin.
const host = '127.0.0.1';
export const BASE_URL = `http://${host}:${port}`;

const config = path.resolve(
	process.env.UNIFIED_MAIL_E2E_CONFIG ?? path.join(worktreeRoot, 'deploy', 'linux', 'config.example.json')
);
const webRoot = path.resolve(
	process.env.UNIFIED_MAIL_E2E_WEB_ROOT ?? path.join(webDir, 'build')
);
const buildCommand = `npm --prefix ${JSON.stringify(webDir)} run build`;

let serverCwd: string;
let backendCommand: string;
if (backend === 'python') {
	const uvicorn =
		process.env.UNIFIED_MAIL_E2E_UVICORN ?? path.join(mainRoot, 'server', '.venv', 'bin', 'uvicorn');
	serverCwd = path.join(worktreeRoot, 'server');
	backendCommand =
		`${JSON.stringify(uvicorn)} app:app --host ${JSON.stringify(host)} --port ${port}`;
} else {
	const goBinary = process.env.UNIFIED_MAIL_E2E_GO_BINARY;
	const scratchBinary = path.join('/tmp', `unified-mail-api-go-e2e-${port}`);
	const launcher = goBinary
		? `exec ${JSON.stringify(goBinary)}`
		: `go build -o ${JSON.stringify(scratchBinary)} ./cmd/unified-mail-api-go && exec ${JSON.stringify(scratchBinary)}`;
	const args = [
		'--config', config,
		'--listen', `${host}:${port}`,
		'--web-root', webRoot,
		'--mode', 'shadow-readonly'
	];
	const syncBinary = process.env.UNIFIED_MAIL_E2E_SYNC_BINARY;
	if (syncBinary) args.push('--sync-binary', syncBinary);
	const contactsHelper = process.env.UNIFIED_MAIL_E2E_CONTACTS_HELPER;
	if (contactsHelper) args.push('--contacts-helper', contactsHelper);
	serverCwd = worktreeRoot;
	backendCommand = `${launcher} ${args.map((arg) => JSON.stringify(arg)).join(' ')}`;
}

export default defineConfig({
	testDir: './e2e',
	fullyParallel: false,
	workers: 1,
	forbidOnly: !!process.env.CI,
	retries: 0,
	reporter: [['list']],
	timeout: 30_000,
	expect: { timeout: 10_000 },
	use: {
		baseURL: BASE_URL,
		trace: 'retain-on-failure'
	},
	projects: [
		{
			name: 'desktop',
			use: { ...devices['Desktop Chrome'], viewport: { width: 1280, height: 800 } }
		},
		{
			name: 'mobile',
			use: { ...devices['Desktop Chrome'], viewport: { width: 390, height: 820 } }
		}
	],
	webServer: {
		command: `${buildCommand} && ${backendCommand}`,
		cwd: serverCwd,
		url: BASE_URL,
		env: {
			...process.env,
			UNIFIED_MAIL_CONFIG: config,
			...(backend === 'python' ? { UNIFIED_MAIL_READ_ONLY: '1' } : {})
		},
		reuseExistingServer: backend === 'python' && !process.env.CI,
		timeout: 120_000
	}
});
