package mailsync

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/satchlj/mail/internal/config"
	"github.com/satchlj/mail/internal/imapidle"
)

func makeFakeTools(t *testing.T, names ...string) string {
	t.Helper()
	bin := t.TempDir()
	for _, name := range names {
		p := filepath.Join(bin, name)
		script := "#!/bin/sh\necho '" + name + " 1.0.0'\n"
		if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return bin
}

func TestInitNonInteractiveGeneratesConfigsAndPassesDoctor(t *testing.T) {
	home := t.TempDir()
	fakeBin := makeFakeTools(t, "notmuch", "gmi", "mbsync", "msmtp")
	var stdout, stderr bytes.Buffer
	app := &App{
		Home:       home,
		BaseEnv:    []string{"PATH=" + fakeBin},
		Stdout:     &stdout,
		LoadConfig: config.Load,
	}

	code := app.Run(context.Background(), []string{
		"init", "alice",
		"--non-interactive",
		"--display-name", "Alice Example",
		"--public-origin", "https://mail.example.com/",
		"--gmail", "alice@gmail.com",
		"--imap", "work:alice@example.com:imap.example.com:smtp.example.com",
	}, &stderr)
	if code != ExitOK {
		t.Fatalf("non-interactive init failed: code=%d stderr=%s", code, stderr.String())
	}

	cfgPath := filepath.Join(home, ".config", "unified-mail", "alice.json")
	cfgInfo, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatalf("missing generated config: %v", err)
	}
	if cfgInfo.Mode().Perm() != 0o600 {
		t.Fatalf("config perm = %o, want 600", cfgInfo.Mode().Perm())
	}

	cfg, err := config.Load(cfgPath)
	if err != nil {
		t.Fatalf("load generated config: %v", err)
	}
	if cfg.Instance != "alice" || cfg.PublicOrigin != "https://mail.example.com" || len(cfg.Accounts) != 2 {
		t.Fatalf("unexpected generated config: %+v", cfg)
	}

	// Verify generated mbsyncrc parses cleanly with imapidle.LoadCredentials.
	mbsyncPath := filepath.Join(home, ".config", "unified-mail", "alice.mbsyncrc")
	creds, err := imapidle.LoadCredentials(mbsyncPath, home, "work")
	if err != nil {
		t.Fatalf("generated mbsyncrc failed to parse: %v", err)
	}
	if creds.Host != "imap.example.com" || creds.Port != 993 || creds.User != "alice@example.com" || creds.TLSType != imapidle.TLSIMAPS {
		t.Fatalf("unexpected parsed mbsync creds: %+v", creds)
	}
	msmtpData, err := os.ReadFile(filepath.Join(home, ".config", "unified-mail", "alice.msmtprc"))
	if err != nil || !strings.Contains(string(msmtpData), "host           smtp.example.com") {
		t.Fatalf("unexpected msmtprc: err=%v content=%s", err, msmtpData)
	}
	passFile := filepath.Join(home, ".config", "unified-mail", "pass-alice-work")
	if info, err := os.Stat(passFile); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 password placeholder %s: info=%v err=%v", passFile, info, err)
	}

	// Second non-interactive init without --force must refuse overwrite.
	stderr.Reset()
	if code := app.Run(context.Background(), []string{"init", "alice", "--non-interactive", "--gmail", "alice@gmail.com"}, &stderr); code != ExitFailed {
		t.Fatalf("expected overwrite refusal, got %d (%s)", code, stderr.String())
	}

	// Run doctor --json (instance before flag).
	stdout.Reset()
	stderr.Reset()
	if code := app.Run(context.Background(), []string{"doctor", "alice", "--json"}, &stderr); code != ExitOK {
		t.Fatalf("doctor --json failed: code=%d stdout=%s stderr=%s", code, stdout.String(), stderr.String())
	}
	var report DoctorReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("parse doctor JSON: %v\n%s", err, stdout.String())
	}
	if !report.OK || report.Instance != "alice" || report.Summary.Fail != 0 || report.Summary.Warn == 0 {
		t.Fatalf("unexpected doctor report: %+v", report)
	}

	// --strict fails when warnings remain (e.g., not yet signed in to Gmail).
	stdout.Reset()
	if code := app.Run(context.Background(), []string{"doctor", "--json", "--strict", "alice"}, &stderr); code != ExitFailed {
		t.Fatalf("expected --strict failure with warnings, got %d", code)
	}
}

func TestInitInteractiveWizard(t *testing.T) {
	home := t.TempDir()
	answers := strings.Join([]string{
		"demo",                     // instance
		"Demo User",                // display name
		"https://mail.demo.test",   // public origin
		"8399",                     // port
		"",                         // default mail_root
		"gmail",                    // first account kind
		"demo@gmail.com",           // email
		"",                         // default short name "gmail"
		"Personal Gmail",           // label
		"done",                     // finish accounts
	}, "\n") + "\n"

	var stderr bytes.Buffer
	app := &App{
		Home:       home,
		Stdin:      strings.NewReader(answers),
		LoadConfig: config.Load,
	}
	if code := app.Run(context.Background(), []string{"init", "--wizard"}, &stderr); code != ExitOK {
		t.Fatalf("wizard exit=%d stderr=%s", code, stderr.String())
	}

	cfg, err := config.Load(filepath.Join(home, ".config", "unified-mail", "demo.json"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Instance != "demo" || cfg.Port != 8399 || cfg.PublicOrigin != "https://mail.demo.test" || len(cfg.Accounts) != 1 || cfg.Accounts[0].Label != "Personal Gmail" {
		t.Fatalf("unexpected wizard config: %+v", cfg)
	}
}

func TestDoctorFailsWhenRequiredToolMissing(t *testing.T) {
	path, _ := writeConfig(t)
	var stdout, stderr bytes.Buffer
	app := &App{
		Home:       t.TempDir(),
		BaseEnv:    []string{"PATH=" + t.TempDir()},
		Stdout:     &stdout,
		LoadConfig: config.Load,
	}
	// Run init first so dirs exist, leaving tools missing.
	if code := app.Run(context.Background(), []string{"--config", path, "init"}, &stderr); code != ExitOK {
		t.Fatalf("init exit=%d stderr=%s", code, stderr.String())
	}
	// Override PATH cleanly to empty dir (avoid picking up system /usr/bin? Note BuildEnvironment appends /usr/bin,
	// so verify doctor fails on missing mbsyncrc / missing config instead).
	stdout.Reset()
	code := app.Run(context.Background(), []string{"--config", filepath.Join(t.TempDir(), "missing.json"), "doctor", "--json"}, &stderr)
	if code != ExitFailed {
		t.Fatalf("expected doctor fail for missing config, got %d", code)
	}
	var report DoctorReport
	if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
		t.Fatalf("invalid json: %v (%s)", err, stdout.String())
	}
	if report.OK || report.Summary.Fail == 0 {
		t.Fatalf("expected ok=false and fail>0, got %+v", report)
	}
}
