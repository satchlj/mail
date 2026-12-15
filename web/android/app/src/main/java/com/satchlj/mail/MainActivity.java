package com.satchlj.mail;

import android.os.Bundle;
import com.getcapacitor.BridgeActivity;

public class MainActivity extends BridgeActivity {
    @Override
    protected void onCreate(Bundle savedInstanceState) {
        registerPlugin(SecureStoragePlugin.class);
        registerPlugin(ExternalNavigationPlugin.class);
        super.onCreate(savedInstanceState);
    }
}
