package mailsync

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/satchlj/mail/internal/config"
	"github.com/satchlj/mail/internal/execenv"
	"github.com/satchlj/mail/internal/imapidle"
)

// DoctorCommand checks prerequisites, configuration, permissions, and account
// readiness, emitting either human-readable text or structured JSON for agents.
const DoctorCommand = "doctor"

// DoctorStatus classifies one diagnostic check.
type DoctorStatus string

const (
	DoctorOK   DoctorStatus = "ok"
	DoctorWarn DoctorStatus = "warn"
	DoctorFail DoctorStatus = "fail"
)

// DoctorCheck is one machine- and human-readable diagnostic result.
type DoctorCheck struct {
	ID      string       `json:"id"`
	Status  DoctorStatus `json:"status"`
	Summary string       `json:"summary"`
	Detail  string       `json:"detail,omitempty"`
	Fix     string       `json:"fix,omitempty"`
}

// DoctorReport is the JSON output emitted by `mail-sync doctor --json`.
type DoctorReport struct {
	OK         bool          `json:"ok"`
	Instance   string        `json:"instance,omitempty"`
	ConfigPath string        `json:"config_path,omitempty"`
	Checks     []DoctorCheck `json:"checks"`
	Summary    DoctorSummary `json:"summary"`
}

// DoctorSummary counts checks by status.
type DoctorSummary struct {
	OK   int `json:"ok"`
	Warn int `json:"warn"`
	Fail int `json:"fail"`
}

func (a *App) handleDoctor(ctx context.Context, configPath string, args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		jsonOut bool
		strict  bool
	)
	fs.BoolVar(&jsonOut, "json", false, "emit machine-readable JSON to stdout")
	fs.BoolVar(&strict, "strict", false, "exit non-zero on warnings as well as failures")
	var leadingInstance string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		leadingInstance = args[0]
		args = args[1:]
	}
	if err := fs.Parse(args); err != nil {
		return ExitUsage
	}
	pos := fs.Args()
	if leadingInstance != "" {
		pos = append([]string{leadingInstance}, pos...)
	}
	if len(pos) > 1 {
		fmt.Fprintln(stderr, "usage: mail-sync [--config <path>] doctor [--json] [--strict] [<instance>]")
		return ExitUsage
	}
	if len(pos) == 1 {
		if !instanceName.MatchString(pos[0]) {
			fmt.Fprintf(stderr, "doctor: invalid instance name %q\n", pos[0])
			return ExitUsage
		}
		if configPath == "" {
			configPath = a.InstanceConfig(pos[0])
		}
	}

	report := a.RunDoctor(ctx, configPath)
	if strict && report.Summary.Warn > 0 {
		report.OK = false
	}

	out := a.stdout()
	if jsonOut {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		_ = enc.Encode(report)
	} else {
		writeDoctorText(out, report)
	}

	if !report.OK {
		return ExitFailed
	}
	return ExitOK
}

// RunDoctor inspects config, tools, directories, hooks, permissions, and
// account credentials without modifying any state.
func (a *App) RunDoctor(ctx context.Context, configPath string) DoctorReport {
	report := DoctorReport{ConfigPath: configPath}
	add := func(c DoctorCheck) {
		report.Checks = append(report.Checks, c)
		switch c.Status {
		case DoctorOK:
			report.Summary.OK++
		case DoctorWarn:
			report.Summary.Warn++
		case DoctorFail:
			report.Summary.Fail++
		}
	}

	load := a.LoadConfig
	if load == nil {
		load = config.Load
	}
	cfg, err := load(configPath)
	if err != nil {
		add(DoctorCheck{
			ID:      "config",
			Status:  DoctorFail,
			Summary: "failed to load instance config",
			Detail:  err.Error(),
			Fix:     "Run `mail-sync init` to create a config or pass `--config <path>`.",
		})
		report.OK = false
		return report
	}
	report.Instance = cfg.Instance

	if configPath == "" {
		if envPath := os.Getenv(config.EnvConfig); envPath != "" {
			configPath = envPath
		}
	}
	report.ConfigPath = configPath

	if configPath != "" {
		if info, statErr := os.Stat(configPath); statErr == nil && info.Mode().Perm()&0o077 != 0 {
			add(DoctorCheck{
				ID:      "config",
				Status:  DoctorWarn,
				Summary: fmt.Sprintf("config loaded (%d account(s)), but permissions are %04o", len(cfg.Accounts), info.Mode().Perm()),
				Detail:  configPath,
				Fix:     fmt.Sprintf("chmod 600 %s", configPath),
			})
		} else {
			add(DoctorCheck{
				ID:      "config",
				Status:  DoctorOK,
				Summary: fmt.Sprintf("config valid (%s, %d account(s))", cfg.Instance, len(cfg.Accounts)),
				Detail:  configPath,
			})
		}
	} else {
		add(DoctorCheck{
			ID:      "config",
			Status:  DoctorOK,
			Summary: fmt.Sprintf("config valid (%s, %d account(s))", cfg.Instance, len(cfg.Accounts)),
		})
	}

	env := a.Environment(cfg)
	var hasLieer, hasMBSync bool
	for _, acct := range cfg.Accounts {
		if acct.Kind == config.KindLieer {
			hasLieer = true
		}
		if acct.Kind == config.KindMBSync {
			hasMBSync = true
		}
	}

	// Required external tools.
	add(checkTool(ctx, env, "tool.notmuch", "notmuch", true, "Install notmuch (e.g. `sudo apt install notmuch`)."))
	if hasLieer {
		add(checkTool(ctx, env, "tool.gmi", "gmi", true, "Install lieer (e.g. `pipx install lieer`)."))
	}
	if hasMBSync {
		add(checkTool(ctx, env, "tool.mbsync", "mbsync", true, "Install isync (e.g. `sudo apt install isync`)."))
		add(checkTool(ctx, env, "tool.msmtp", "msmtp", true, "Install msmtp (e.g. `sudo apt install msmtp`)."))
	}
	add(checkOptionalPDFBrowser(env))

	// Core directories.
	add(checkWritableDir("dir.mail_root", cfg.MailRoot, fmt.Sprintf("Run `mail-sync --config %s init`.", configPath)))
	add(checkWritableDir("dir.state_dir", cfg.StateDir, fmt.Sprintf("Run `mail-sync --config %s init`.", configPath)))

	// Notmuch config, hook, and xapian index.
	add(checkNotmuchConfig(cfg, configPath))
	add(checkPostNewHook(cfg, configPath))
	add(checkNotmuchDB(cfg))

	// Public origin guidance.
	if strings.TrimSpace(cfg.PublicOrigin) == "" {
		add(DoctorCheck{
			ID:      "public_origin",
			Status:  DoctorWarn,
			Summary: "public_origin is not set (localhost-only mode)",
			Fix:     "Set `public_origin` (e.g. \"https://mail.example.com\") in your config to enable browser Gmail OAuth behind a reverse proxy.",
		})
	} else {
		add(DoctorCheck{
			ID:      "public_origin",
			Status:  DoctorOK,
			Summary: "public_origin configured: " + cfg.PublicOrigin,
		})
	}

	// Gmail OAuth client file (if any Lieer accounts).
	if hasLieer {
		add(checkGmailOAuthClient(cfg))
	}

	// Per-account checks.
	for _, acct := range cfg.Accounts {
		add(checkAccount(a.Home, cfg, acct, configPath))
	}

	report.OK = report.Summary.Fail == 0
	return report
}

func checkTool(ctx context.Context, env []string, id, name string, required bool, fix string) DoctorCheck {
	path, err := execenv.LookPath(name, env)
	if err != nil {
		status := DoctorWarn
		if required {
			status = DoctorFail
		}
		return DoctorCheck{
			ID:      id,
			Status:  status,
			Summary: fmt.Sprintf("%s not found on PATH", name),
			Fix:     fix,
		}
	}
	ver := toolVersion(ctx, path, env)
	detail := path
	if ver != "" {
		detail = path + " (" + ver + ")"
	}
	return DoctorCheck{
		ID:      id,
		Status:  DoctorOK,
		Summary: fmt.Sprintf("%s available", name),
		Detail:  detail,
	}
}

func toolVersion(ctx context.Context, bin string, env []string) string {
	vctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(vctx, bin, "--version")
	cmd.Env = env
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	line := strings.TrimSpace(strings.SplitN(string(out), "\n", 2)[0])
	if len(line) > 80 {
		line = line[:80]
	}
	return line
}

func checkOptionalPDFBrowser(env []string) DoctorCheck {
	for _, cand := range []string{"chromium", "chromium-browser", "google-chrome", "google-chrome-stable"} {
		if path, err := execenv.LookPath(cand, env); err == nil {
			return DoctorCheck{
				ID:      "tool.pdf_browser",
				Status:  DoctorOK,
				Summary: "PDF export browser available (" + cand + ")",
				Detail:  path,
			}
		}
	}
	return DoctorCheck{
		ID:      "tool.pdf_browser",
		Status:  DoctorOK,
		Summary: "no Chromium binary on PATH (optional — only needed for PDF export)",
	}
}

func checkWritableDir(id, dir, fix string) DoctorCheck {
	info, err := os.Stat(dir)
	if err != nil {
		return DoctorCheck{
			ID:      id,
			Status:  DoctorFail,
			Summary: fmt.Sprintf("directory missing: %s", dir),
			Detail:  err.Error(),
			Fix:     fix,
		}
	}
	if !info.IsDir() {
		return DoctorCheck{
			ID:      id,
			Status:  DoctorFail,
			Summary: fmt.Sprintf("path is not a directory: %s", dir),
		}
	}
	if info.Mode().Perm()&0o077 != 0 {
		return DoctorCheck{
			ID:      id,
			Status:  DoctorWarn,
			Summary: fmt.Sprintf("directory %s has broad permissions (%04o)", dir, info.Mode().Perm()),
			Fix:     fmt.Sprintf("chmod 700 %s", dir),
		}
	}
	return DoctorCheck{
		ID:      id,
		Status:  DoctorOK,
		Summary: fmt.Sprintf("directory ready: %s", dir),
	}
}

func checkNotmuchConfig(cfg *config.Config, configPath string) DoctorCheck {
	f, err := os.Open(cfg.NotmuchConfig)
	if err != nil {
		return DoctorCheck{
			ID:      "notmuch.config",
			Status:  DoctorFail,
			Summary: fmt.Sprintf("notmuch config missing: %s", cfg.NotmuchConfig),
			Fix:     fmt.Sprintf("Run `mail-sync --config %s init`.", configPath),
		}
	}
	defer f.Close()
	dbPath := ""
	section := ""
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.ToLower(strings.TrimSpace(line[1 : len(line)-1]))
			continue
		}
		if section == "database" {
			if k, v, ok := strings.Cut(line, "="); ok && strings.TrimSpace(k) == "path" {
				dbPath = strings.TrimSpace(v)
				break
			}
		}
	}
	if dbPath != "" && canonicalPath(dbPath) != canonicalPath(cfg.MailRoot) {
		return DoctorCheck{
			ID:      "notmuch.config",
			Status:  DoctorFail,
			Summary: "notmuch database.path does not match config mail_root",
			Detail:  fmt.Sprintf("notmuch=%s config=%s", dbPath, cfg.MailRoot),
			Fix:     fmt.Sprintf("Set `path=%s` under `[database]` in %s.", cfg.MailRoot, cfg.NotmuchConfig),
		}
	}
	return DoctorCheck{
		ID:      "notmuch.config",
		Status:  DoctorOK,
		Summary: "notmuch config matches mail_root",
		Detail:  cfg.NotmuchConfig,
	}
}

func canonicalPath(p string) string {
	cleaned := filepath.Clean(p)
	if resolved, err := filepath.EvalSymlinks(cleaned); err == nil {
		return filepath.Clean(resolved)
	}
	return cleaned
}

func checkPostNewHook(cfg *config.Config, configPath string) DoctorCheck {
	hook := filepath.Join(cfg.MailRoot, ".notmuch", "hooks", "post-new")
	info, err := os.Stat(hook)
	if err != nil {
		return DoctorCheck{
			ID:      "notmuch.hook",
			Status:  DoctorFail,
			Summary: "notmuch post-new hook missing",
			Detail:  hook,
			Fix:     fmt.Sprintf("Run `mail-sync --config %s init`.", configPath),
		}
	}
	if info.Mode().Perm()&0o111 == 0 {
		return DoctorCheck{
			ID:      "notmuch.hook",
			Status:  DoctorFail,
			Summary: "notmuch post-new hook is not executable",
			Detail:  hook,
			Fix:     fmt.Sprintf("chmod +x %s", hook),
		}
	}
	return DoctorCheck{
		ID:      "notmuch.hook",
		Status:  DoctorOK,
		Summary: "notmuch post-new hook installed and executable",
		Detail:  hook,
	}
}

func checkNotmuchDB(cfg *config.Config) DoctorCheck {
	xapianDir := filepath.Join(cfg.MailRoot, ".notmuch", "xapian")
	if _, err := os.Stat(xapianDir); err != nil {
		return DoctorCheck{
			ID:      "notmuch.db",
			Status:  DoctorWarn,
			Summary: "notmuch database not initialized yet",
			Detail:  xapianDir,
			Fix:     fmt.Sprintf("Run `NOTMUCH_CONFIG=%s notmuch new` (or run your first sync).", cfg.NotmuchConfig),
		}
	}
	return DoctorCheck{
		ID:      "notmuch.db",
		Status:  DoctorOK,
		Summary: "notmuch database initialized",
		Detail:  xapianDir,
	}
}

func checkGmailOAuthClient(cfg *config.Config) DoctorCheck {
	info, err := os.Stat(cfg.GmailOAuthClient)
	if err != nil {
		return DoctorCheck{
			ID:      "gmail.oauth_client",
			Status:  DoctorWarn,
			Summary: "Gmail OAuth client JSON not installed yet",
			Detail:  cfg.GmailOAuthClient,
			Fix:     "Upload your Google OAuth client JSON in Settings -> Gmail OAuth, or save it to " + cfg.GmailOAuthClient,
		}
	}
	data, err := os.ReadFile(cfg.GmailOAuthClient)
	if err != nil || !json.Valid(data) {
		return DoctorCheck{
			ID:      "gmail.oauth_client",
			Status:  DoctorFail,
			Summary: "Gmail OAuth client file is not valid JSON",
			Detail:  cfg.GmailOAuthClient,
			Fix:     "Replace with a valid Google Cloud OAuth client JSON file.",
		}
	}
	if info.Mode().Perm()&0o077 != 0 {
		return DoctorCheck{
			ID:      "gmail.oauth_client",
			Status:  DoctorWarn,
			Summary: fmt.Sprintf("Gmail OAuth client file has broad permissions (%04o)", info.Mode().Perm()),
			Detail:  cfg.GmailOAuthClient,
			Fix:     fmt.Sprintf("chmod 600 %s", cfg.GmailOAuthClient),
		}
	}
	return DoctorCheck{
		ID:      "gmail.oauth_client",
		Status:  DoctorOK,
		Summary: "Gmail OAuth client JSON ready",
		Detail:  cfg.GmailOAuthClient,
	}
}

func checkAccount(home string, cfg *config.Config, acct *config.Account, configPath string) DoctorCheck {
	id := "account." + acct.Name
	dir := filepath.Join(cfg.MailRoot, acct.PathSegment)
	if _, err := os.Stat(dir); err != nil {
		return DoctorCheck{
			ID:      id,
			Status:  DoctorFail,
			Summary: fmt.Sprintf("%s (%s): account directory missing", acct.Name, acct.Kind),
			Detail:  dir,
			Fix:     fmt.Sprintf("Run `mail-sync --config %s init`.", configPath),
		}
	}

	if acct.Kind == config.KindLieer {
		if _, err := os.Stat(filepath.Join(dir, ".gmailieer.json")); err != nil {
			return DoctorCheck{
				ID:      id,
				Status:  DoctorFail,
				Summary: fmt.Sprintf("%s (lieer): .gmailieer.json missing", acct.Name),
				Fix:     fmt.Sprintf("Run `mail-sync --config %s init`.", configPath),
			}
		}
		credPath := filepath.Join(dir, lieerCredentials)
		info, err := os.Stat(credPath)
		if err != nil {
			return DoctorCheck{
				ID:      id,
				Status:  DoctorWarn,
				Summary: fmt.Sprintf("%s (lieer): not signed in to Google yet", acct.Name),
				Detail:  credPath,
				Fix:     fmt.Sprintf("Connect in Settings -> Gmail OAuth or run `mail-sync --config %s auth %s`.", configPath, acct.Name),
			}
		}
		if info.Mode().Perm()&0o077 != 0 {
			return DoctorCheck{
				ID:      id,
				Status:  DoctorWarn,
				Summary: fmt.Sprintf("%s (lieer): credentials file has broad permissions (%04o)", acct.Name, info.Mode().Perm()),
				Detail:  credPath,
				Fix:     fmt.Sprintf("chmod 600 %s", credPath),
			}
		}
		return DoctorCheck{
			ID:      id,
			Status:  DoctorOK,
			Summary: fmt.Sprintf("%s (lieer): configured and signed in", acct.Name),
			Detail:  strings.Join(acct.Addresses, ", "),
		}
	}

	// mbsync account: validate mbsyncrc parses cleanly for this channel.
	rcPath := acct.MBSyncConfig
	if rcPath == "" {
		rcPath = filepath.Join(home, ".mbsyncrc")
	}
	creds, err := imapidle.LoadCredentials(acct.MBSyncConfig, home, acct.Channel)
	if err != nil {
		return DoctorCheck{
			ID:      id,
			Status:  DoctorFail,
			Summary: fmt.Sprintf("%s (mbsync): invalid or missing mbsync channel %q", acct.Name, acct.Channel),
			Detail:  err.Error(),
			Fix:     fmt.Sprintf("Check %s defines Channel %q with an IMAPStore.", rcPath, acct.Channel),
		}
	}
	if info, statErr := os.Stat(rcPath); statErr == nil && info.Mode().Perm()&0o077 != 0 {
		return DoctorCheck{
			ID:      id,
			Status:  DoctorWarn,
			Summary: fmt.Sprintf("%s (mbsync): %s has broad permissions (%04o)", acct.Name, rcPath, info.Mode().Perm()),
			Fix:     fmt.Sprintf("chmod 600 %s", rcPath),
		}
	}
	return DoctorCheck{
		ID:      id,
		Status:  DoctorOK,
		Summary: fmt.Sprintf("%s (mbsync): channel %q -> %s", acct.Name, acct.Channel, creds.Address()),
		Detail:  strings.Join(acct.Addresses, ", "),
	}
}

func writeDoctorText(w io.Writer, report DoctorReport) {
	if report.Instance != "" {
		fmt.Fprintf(w, "Doctor (%s)\n", report.Instance)
	} else {
		fmt.Fprintln(w, "Doctor")
	}
	for _, c := range report.Checks {
		tag := "[OK]  "
		switch c.Status {
		case DoctorWarn:
			tag = "[WARN]"
		case DoctorFail:
			tag = "[FAIL]"
		}
		fmt.Fprintf(w, "%s %-20s %s\n", tag, c.ID, c.Summary)
		if c.Detail != "" && c.Status != DoctorOK {
			fmt.Fprintf(w, "       detail: %s\n", c.Detail)
		}
		if c.Fix != "" {
			fmt.Fprintf(w, "       fix:    %s\n", c.Fix)
		}
	}
	fmt.Fprintf(w, "\nSummary: %d ok, %d warn, %d fail\n", report.Summary.OK, report.Summary.Warn, report.Summary.Fail)
}
