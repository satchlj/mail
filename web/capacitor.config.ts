/// <reference types="@capacitor/push-notifications" />

import type { CapacitorConfig } from '@capacitor/cli';

const config: CapacitorConfig = {
	appId: 'com.satchlj.mail',
	appName: 'Mail',
	webDir: process.env.UNIFIED_MAIL_WEB_BUILD_DIR || 'build',
	android: {
		// Match the secure local origin allowed by the API's narrow CORS policy.
		// The actual mail API remains HTTPS and is configured at web build time.
		allowMixedContent: false
	},
	plugins: {
		CapacitorHttp: {
			// Keep fetch() on the WebView's own network stack. Android's native
			// HttpURLConnection, which this plugin uses, waits out its whole connect
			// timeout on networks with broken IPv6 before trying IPv4, which kept
			// the app on its startup screen for 15s or more. The front door and
			// Authelia allow the app's origin (https://localhost) by CORS.
			enabled: false
		},
		PushNotifications: {
			presentationOptions: ['alert', 'sound']
		}
	}
};

export default config;
