package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestOverlayRoundTripsBlockedSendersAlongsideUnknownFields(t *testing.T) {
	var overlay Overlay
	input := `{"accounts":{},"blocked_senders":[{"pattern":"*@x.com","created_at":7}],"future":{"keep":true}}`
	if err := json.Unmarshal([]byte(input), &overlay); err != nil {
		t.Fatal(err)
	}
	if len(overlay.BlockedSenders) != 1 || overlay.BlockedSenders[0] != (BlockedSender{Pattern: "*@x.com", CreatedAt: 7}) {
		t.Fatalf("blocked = %#v", overlay.BlockedSenders)
	}
	if _, kept := overlay.Unknown["blocked_senders"]; kept {
		t.Fatal("blocked_senders was also kept as an unknown field")
	}
	encoded, err := json.Marshal(overlay)
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(encoded, &fields); err != nil {
		t.Fatal(err)
	}
	if string(fields["future"]) != `{"keep":true}` || string(fields["blocked_senders"]) != `[{"pattern":"*@x.com","created_at":7}]` {
		t.Fatalf("encoded = %s", encoded)
	}
	// An emptied list disappears rather than lingering as [].
	overlay.BlockedSenders = nil
	if encoded, _ = json.Marshal(overlay); strings.Contains(string(encoded), "blocked_senders") {
		t.Fatalf("encoded = %s", encoded)
	}
}

func TestLoadRequiresConfigPath(t *testing.T) {
	t.Setenv("MAIL_CONFIG", "")
	t.Setenv(EnvConfig, "")
	if _, err := Load(""); err == nil {
		t.Fatal("expected error when no config path or env var is set")
	}
}

func TestLoadExplicitAndEnvironmentConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	data := `{"instance":"t","mail_root":"` + dir + `/mail","notmuch_config":"` + dir + `/notmuch","state_dir":"` + dir + `/state","port":1,"accounts":[{"name":"work","kind":"mbsync","tag":"work","channel":"c","mbsync_config":"` + dir + `/rc","folders":{"inbox":"INBOX"}}]}`
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvConfig, path)
	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Accounts[0].MBSyncConfig != filepath.Join(dir, "rc") || cfg.Accounts[0].Label != "work" {
		t.Fatalf("account = %#v", cfg.Accounts[0])
	}
	if cfg.NativeOrigins[0] != "https://localhost" {
		t.Fatalf("origins = %v", cfg.NativeOrigins)
	}
}

func TestNativeOriginsDefaultsOnlyWhenOmitted(t *testing.T) {
	base := `{"instance":"t","mail_root":"/tmp/m","notmuch_config":"/tmp/n","state_dir":"/tmp/s","port":1,"accounts":[]`
	tests := []struct {
		name   string
		suffix string
		want   []string
	}{
		{name: "omitted", suffix: `}`, want: []string{"https://localhost", "capacitor://localhost"}},
		{name: "explicit empty", suffix: `,"native_origins":[]}`, want: []string{}},
		{name: "explicit values", suffix: `,"native_origins":["https://native.example"]}`, want: []string{"https://native.example"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := parse([]byte(base+tc.suffix), "test")
			if err != nil {
				t.Fatal(err)
			}
			if len(cfg.NativeOrigins) != len(tc.want) {
				t.Fatalf("origins = %v, want %v", cfg.NativeOrigins, tc.want)
			}
			for i := range tc.want {
				if cfg.NativeOrigins[i] != tc.want[i] {
					t.Fatalf("origins = %v, want %v", cfg.NativeOrigins, tc.want)
				}
			}
			if tc.name == "explicit empty" && cfg.NativeOrigins == nil {
				t.Fatal("explicit empty native_origins became nil")
			}
		})
	}
}

func TestOverlayIsIdempotentAndTolerant(t *testing.T) {
	cfg, err := parse([]byte(`{"instance":"t","mail_root":"/tmp/m","notmuch_config":"/tmp/n","state_dir":"/tmp/s","port":1,"accounts":[{"name":"gmail","kind":"lieer","tag":"g","lieer_dir":"account.g","label":"Gmail","short_label":"g"},{"name":"work","kind":"mbsync","tag":"w","channel":"w"}]}`), "test")
	if err != nil {
		t.Fatal(err)
	}
	label, short, display := "Personal", "p", "Alice"
	cfg.ApplyOverlay(Overlay{Accounts: map[string]AccountOverlay{
		"gmail": {Label: &label, ShortLabel: &short, DisplayName: &display},
		"stale": {Label: &label},
	}, DefaultFrom: "gmail"})
	if cfg.Accounts[0].Label != "Personal" || cfg.Accounts[0].DisplayName != "Alice" || cfg.DefaultFrom != "gmail" {
		t.Fatalf("overlay not applied: %#v", cfg.Accounts[0])
	}
	empty := ""
	cfg.ApplyOverlay(Overlay{Accounts: map[string]AccountOverlay{"gmail": {DisplayName: &empty}}})
	if cfg.Accounts[0].Label != "Gmail" || cfg.Accounts[0].ShortLabel != "g" || cfg.Accounts[0].DisplayName != "" || cfg.DefaultFrom != "" {
		t.Fatalf("overlay not reset: %#v", cfg.Accounts[0])
	}
}

func TestLoadOverlayMissingCorruptAndValid(t *testing.T) {
	dir := t.TempDir()
	cfg, err := parse([]byte(`{"instance":"t","mail_root":"/tmp/m","notmuch_config":"/tmp/n","state_dir":"`+dir+`","port":1,"accounts":[]}`), "test")
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.LoadOverlay(); len(got.Accounts) != 0 || got.DefaultFrom != "" {
		t.Fatalf("missing overlay = %#v", got)
	}
	if err := os.WriteFile(cfg.SettingsFile(), []byte("bad"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := cfg.LoadOverlay(); got.DefaultFrom != "" {
		t.Fatalf("corrupt overlay = %#v", got)
	}
	if err := os.WriteFile(cfg.SettingsFile(), []byte(`{"default_from":"work"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := cfg.LoadOverlay(); got.DefaultFrom != "work" {
		t.Fatalf("valid overlay = %#v", got)
	}
}

func TestValidationAndAddressLookup(t *testing.T) {
	if _, err := parse([]byte(`{"instance":"t","mail_root":"/m","notmuch_config":"/n","state_dir":"/s","accounts":[{"name":"x","kind":"bad","tag":"x"}]}`), "test"); err == nil {
		t.Fatal("expected bad kind error")
	}
	for name, data := range map[string]string{
		"reserved unified name": `{"instance":"t","mail_root":"/m","notmuch_config":"/n","state_dir":"/s","accounts":[{"name":"unified","kind":"lieer","tag":"x"}]}`,
		"duplicate tags":        `{"instance":"t","mail_root":"/m","notmuch_config":"/n","state_dir":"/s","accounts":[{"name":"x","kind":"lieer","tag":"same"},{"name":"y","kind":"lieer","tag":"same"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := parse([]byte(data), "test"); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
	cfg, err := parse([]byte(`{"instance":"t","mail_root":"/m","notmuch_config":"/n","state_dir":"/s","accounts":[{"name":"x","kind":"mbsync","tag":"x","channel":"x","addresses":["Me@Example.com"]}]}`), "test")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.AccountForFrom("me@example.COM") != cfg.Accounts[0] || cfg.AccountForFrom("x") != cfg.Accounts[0] || cfg.AccountForFrom("none") != nil {
		t.Fatal("address lookup mismatch")
	}
}

func TestSyncIntervalDefaultAndFloor(t *testing.T) {
	base := `{"instance":"t","mail_root":"/m","notmuch_config":"/n","state_dir":"/s","accounts":[]`
	tests := []struct {
		name    string
		suffix  string
		want    int
		wantErr bool
	}{
		{name: "omitted", suffix: `}`, want: DefaultSyncIntervalSeconds},
		{name: "explicit", suffix: `,"sync_interval_seconds":300}`, want: 300},
		{name: "at floor", suffix: `,"sync_interval_seconds":30}`, want: MinSyncIntervalSeconds},
		{name: "below floor", suffix: `,"sync_interval_seconds":29}`, wantErr: true},
		{name: "negative", suffix: `,"sync_interval_seconds":-1}`, wantErr: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := parse([]byte(base+tc.suffix), "test")
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected interval validation error")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.SyncIntervalSeconds != tc.want {
				t.Fatalf("interval = %d, want %d", cfg.SyncIntervalSeconds, tc.want)
			}
		})
	}
}

func TestIdleWatchedDefaultsOnForMBSyncOnly(t *testing.T) {
	cfg, err := parse([]byte(`{"instance":"t","mail_root":"/m","notmuch_config":"/n","state_dir":"/s","accounts":[
		{"name":"a","kind":"mbsync","tag":"a","channel":"a"},
		{"name":"b","kind":"mbsync","tag":"b","channel":"b","idle":false},
		{"name":"c","kind":"mbsync","tag":"c","channel":"c","idle":true},
		{"name":"d","kind":"lieer","tag":"d"}]}`), "test")
	if err != nil {
		t.Fatal(err)
	}
	want := []bool{true, false, true, false}
	for i, account := range cfg.Accounts {
		if got := account.IdleWatched(); got != want[i] {
			t.Fatalf("account %q watched = %v, want %v", account.Name, got, want[i])
		}
	}
}

func TestLinuxExampleConfigLoads(t *testing.T) {
	cfg, err := Load(filepath.Join("..", "..", "deploy", "linux", "config.example.json"))
	if err != nil {
		t.Fatalf("load linux example config: %v", err)
	}
	if cfg.Instance != "alice" || len(cfg.Accounts) != 2 || cfg.PublicOrigin != "https://mail.example.com" {
		t.Fatalf("unexpected example config: instance=%q accounts=%d origin=%q", cfg.Instance, len(cfg.Accounts), cfg.PublicOrigin)
	}
}
