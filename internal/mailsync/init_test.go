package mailsync

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/satchlj/mail/internal/config"
)

func TestRunInitCreatesLayoutNotmuchConfigAndHook(t *testing.T) {
	path, cfg := writeConfig(t)
	app := &App{Home: t.TempDir(), LoadConfig: config.Load}
	var stderr bytes.Buffer
	if code := app.Run(context.Background(), []string{"--config", path, "init"}, &stderr); code != ExitOK {
		t.Fatalf("init exit=%d stderr=%s", code, stderr.String())
	}

	nmData, err := os.ReadFile(cfg.NotmuchConfig)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(nmData), "path="+cfg.MailRoot) || !strings.Contains(string(nmData), "exclude_tags=deleted;spam;") {
		t.Fatalf("unexpected notmuch config:\n%s", nmData)
	}

	hookPath := filepath.Join(cfg.MailRoot, ".notmuch", "hooks", "post-new")
	hookInfo, err := os.Stat(hookPath)
	if err != nil || hookInfo.Mode().Perm()&0o111 == 0 {
		t.Fatalf("hook stat=%v err=%v", hookInfo, err)
	}
	hookData, _ := os.ReadFile(hookPath)
	if !strings.Contains(string(hookData), "notmuch tag +gmail -- 'path:account.gmail/** and not tag:gmail'") ||
		!strings.Contains(string(hookData), "notmuch tag +migadu -- 'path:account.migadu/** and not tag:migadu'") {
		t.Fatalf("unexpected hook:\n%s", hookData)
	}

	gmiConf := filepath.Join(cfg.MailRoot, "account.gmail", ".gmailieer.json")
	if _, err := os.Stat(gmiConf); err != nil {
		t.Fatalf("missing %s: %v", gmiConf, err)
	}

	// Re-running init preserves custom edits to .notmuch-config.
	if err := os.WriteFile(cfg.NotmuchConfig, []byte("# custom\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stderr.Reset()
	if code := app.Run(context.Background(), []string{"--config", path, "init"}, &stderr); code != ExitOK {
		t.Fatalf("second init exit=%d stderr=%s", code, stderr.String())
	}
	nmAfter, _ := os.ReadFile(cfg.NotmuchConfig)
	if string(nmAfter) != "# custom\n" {
		t.Fatalf("init overwrote existing notmuch config: %q", nmAfter)
	}
}
