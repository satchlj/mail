package mailsync

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/satchlj/mail/internal/config"
)

type authCall struct {
	argv []string
	dir  string
}

func writeAuthConfig(t *testing.T, client string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	data := fmt.Sprintf(`{"instance":"t","mail_root":%q,"notmuch_config":%q,"state_dir":%q,"port":1,"gmail_oauth_client":%q,"accounts":[`+
		`{"name":"gmail","kind":"lieer","tag":"gmail"},`+
		`{"name":"migadu","kind":"mbsync","tag":"migadu","channel":"c","folders":{"inbox":"INBOX"}},`+
		`{"name":"work","kind":"lieer","tag":"work","lieer_dir":"work-dir"}]}`,
		filepath.Join(dir, "mail"), filepath.Join(dir, "notmuch-config"), filepath.Join(dir, "state"), client)
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func authApp(calls *[]authCall, fail map[string]bool) *App {
	return &App{Home: "/home", LoadConfig: config.Load, AuthRun: func(_ context.Context, argv []string, dir string, _ []string) error {
		*calls = append(*calls, authCall{argv, dir})
		if fail[filepath.Base(dir)] {
			return fmt.Errorf("exit status 1")
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dir, lieerCredentials), []byte("{}"), 0o644)
	}}
}

func TestAuthSignsInEveryLieerAccountWithTheConfiguredClient(t *testing.T) {
	client := filepath.Join(t.TempDir(), "client.json")
	if err := os.WriteFile(client, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := writeAuthConfig(t, client)
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	var calls []authCall
	var stderr bytes.Buffer
	if code := authApp(&calls, nil).Run(context.Background(), []string{"--config", path, "auth"}, &stderr); code != ExitOK {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	argv := []string{"gmi", "auth", "--force", "-c", cfg.GmailOAuthClient}
	want := []authCall{
		{argv, filepath.Join(cfg.MailRoot, "account.gmail")},
		{argv, filepath.Join(cfg.MailRoot, "work-dir")},
	}
	if !reflect.DeepEqual(calls, want) {
		t.Fatalf("calls = %#v, want %#v", calls, want)
	}
	info, err := os.Stat(filepath.Join(cfg.MailRoot, "account.gmail", lieerCredentials))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("token file mode = %v, want 0600", info.Mode().Perm())
	}
}

func TestAuthOneAccountAndFailures(t *testing.T) {
	client := filepath.Join(t.TempDir(), "client.json")
	if err := os.WriteFile(client, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := writeAuthConfig(t, client)

	var calls []authCall
	if code := authApp(&calls, nil).Run(context.Background(), []string{"--config", path, "auth", "work"}, &bytes.Buffer{}); code != ExitOK || len(calls) != 1 || filepath.Base(calls[0].dir) != "work-dir" {
		t.Fatalf("auth work: exit %d, calls %#v", code, calls)
	}

	calls = nil
	if code := authApp(&calls, nil).Run(context.Background(), []string{"--config", path, "auth", "migadu"}, &bytes.Buffer{}); code != ExitUsage || len(calls) != 0 {
		t.Fatalf("auth of an mbsync account: exit %d, calls %#v", code, calls)
	}

	calls = nil
	if code := authApp(&calls, map[string]bool{"account.gmail": true}).Run(context.Background(), []string{"--config", path, "auth"}, &bytes.Buffer{}); code != ExitFailed || len(calls) != 2 {
		t.Fatalf("one failure: exit %d, calls %#v (later accounts must still run)", code, calls)
	}

	calls = nil
	missing := writeAuthConfig(t, filepath.Join(t.TempDir(), "absent.json"))
	if code := authApp(&calls, nil).Run(context.Background(), []string{"--config", missing, "auth"}, &bytes.Buffer{}); code != ExitFailed || len(calls) != 0 {
		t.Fatalf("missing client file: exit %d, calls %#v", code, calls)
	}
}

func TestAuthNamesTheInstance(t *testing.T) {
	client := filepath.Join(t.TempDir(), "client.json")
	if err := os.WriteFile(client, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	src, err := os.ReadFile(writeAuthConfig(t, client))
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	configDir := filepath.Join(home, ".config", "unified-mail")
	if err := os.MkdirAll(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "alice.json"), src, 0o600); err != nil {
		t.Fatal(err)
	}

	var calls []authCall
	app := authApp(&calls, nil)
	app.Home = home
	if code := app.Run(context.Background(), []string{"auth", "alice", "work"}, &bytes.Buffer{}); code != ExitOK || len(calls) != 1 || filepath.Base(calls[0].dir) != "work-dir" {
		t.Fatalf("auth alice work: exit %d, calls %#v", code, calls)
	}
	calls = nil
	if code := app.Run(context.Background(), []string{"auth", "alice"}, &bytes.Buffer{}); code != ExitOK || len(calls) != 2 {
		t.Fatalf("auth alice: exit %d, calls %#v", code, calls)
	}
	for _, args := range [][]string{{"auth"}, {"auth", "../alice"}, {"auth", "alice", "work", "extra"}} {
		calls = nil
		if code := app.Run(context.Background(), args, &bytes.Buffer{}); code != ExitUsage || len(calls) != 0 {
			t.Fatalf("%v: exit %d, calls %#v", args, code, calls)
		}
	}
	if code := app.Run(context.Background(), []string{"auth", "nobody"}, &bytes.Buffer{}); code != ExitFailed {
		t.Fatalf("auth of a missing instance: exit %d", code)
	}
}

func TestGmailOAuthClientDefault(t *testing.T) {
	_, cfg := writeConfig(t)
	home, _ := os.UserHomeDir()
	if want := filepath.Join(home, ".config", "unified-mail", "gmail-oauth-client.json"); cfg.GmailOAuthClient != want {
		t.Fatalf("GmailOAuthClient = %q, want %q", cfg.GmailOAuthClient, want)
	}
}
