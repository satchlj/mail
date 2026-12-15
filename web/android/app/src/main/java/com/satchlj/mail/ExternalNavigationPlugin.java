package com.satchlj.mail;

import android.content.ActivityNotFoundException;
import android.content.Intent;
import android.app.Activity;
import android.content.pm.PackageManager;
import android.content.pm.ResolveInfo;
import android.net.Uri;
import com.getcapacitor.Plugin;
import com.getcapacitor.PluginCall;
import com.getcapacitor.PluginMethod;
import com.getcapacitor.annotation.CapacitorPlugin;
import java.util.Locale;

/** Opens email links outside the WebView using the user's Android defaults. */
@CapacitorPlugin(name = "ExternalNavigation")
public class ExternalNavigationPlugin extends Plugin {
    @PluginMethod
    public void open(PluginCall call) {
        String value = call.getString("url");
        if (value == null || value.isBlank()) {
            call.reject("url is required");
            return;
        }

        Uri uri = Uri.parse(value);
        String scheme = uri.getScheme();
        scheme = scheme == null ? "" : scheme.toLowerCase(Locale.ROOT);
        if (!scheme.equals("http") && !scheme.equals("https") && !scheme.equals("geo")) {
            call.reject("unsupported external URL scheme");
            return;
        }

        Intent intent = new Intent(Intent.ACTION_VIEW, uri);
        intent.addCategory(Intent.CATEGORY_BROWSABLE);

        // Android may otherwise hand an HTTPS link to its associated native app
        // or back to this WebView. Honor the user's chosen default browser for
        // ordinary web links; geo: remains available to their maps app.
        if (scheme.equals("http") || scheme.equals("https")) {
            PackageManager manager = getContext().getPackageManager();
            Intent browserProbe = new Intent(
                Intent.ACTION_VIEW,
                Uri.parse("https://www.example.com/")
            );
            browserProbe.addCategory(Intent.CATEGORY_BROWSABLE);
            ResolveInfo browser = manager.resolveActivity(
                browserProbe,
                PackageManager.MATCH_DEFAULT_ONLY
            );
            if (
                browser != null &&
                browser.activityInfo != null &&
                !browser.activityInfo.packageName.equals("android")
            ) {
                intent.setPackage(browser.activityInfo.packageName);
            }
        }

        try {
            Activity activity = getActivity();
            if (activity == null) {
                call.reject("application is not currently active");
                return;
            }
            activity.startActivity(intent);
            call.resolve();
        } catch (ActivityNotFoundException error) {
            call.reject("no application can open this link", error);
        }
    }
}
