package mailsync

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/satchlj/mail/internal/atomicfile"
	"github.com/satchlj/mail/internal/config"
)

type stringSliceFlag []string

func (s *stringSliceFlag) String() string { return strings.Join(*s, ",") }
func (s *stringSliceFlag) Set(v string) error {
	*s = append(*s, v)
	return nil
}

type wizardAccount struct {
	Name       string
	Kind       config.Kind
	Email      string
	Label      string
	ShortLabel string
	IMAPHost   string
	IMAPPort   int
	SMTPHost   string
	SMTPPort   int
	PassCmd    string
	PassFile   string // optional 0600 placeholder file to create if absent
}

type wizardSpec struct {
	Instance         string
	ConfigPath       string
	DisplayName      string
	PublicOrigin     string
	Port             int
	MailRoot         string
	StateDir         string
	NotmuchConfig    string
	GmailOAuthClient string
	Accounts         []wizardAccount
	Force            bool
}

var accountSlugRe = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// handleInit routes `mail-sync init`:
//   - Existing config with no wizard/generation flags → idempotent bootstrap (RunInit).
//   - `--non-interactive` or `--gmail`/`--imap` flags → deterministic non-interactive config generation + RunInit.
//   - `--wizard` or missing config file → interactive human setup wizard + RunInit.
func (a *App) handleInit(configPath string, args []string, stderr io.Writer) int {
	fs := flag.NewFlagSet("init", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		wizardMode       bool
		nonInteractive   bool
		force            bool
		instance         string
		displayName      string
		publicOrigin     string
		port             int
		mailRoot         string
		stateDir         string
		notmuchConfig    string
		gmailOAuthClient string
		gmailSpecs       stringSliceFlag
		imapSpecs        stringSliceFlag
	)
	fs.BoolVar(&wizardMode, "wizard", false, "run the interactive setup wizard")
	fs.BoolVar(&nonInteractive, "non-interactive", false, "generate config from flags without prompting")
	fs.BoolVar(&force, "force", false, "overwrite existing config, mbsyncrc, and msmtprc files")
	fs.StringVar(&instance, "instance", "", "instance name (default: current username)")
	fs.StringVar(&displayName, "display-name", "", "display name for outgoing mail")
	fs.StringVar(&publicOrigin, "public-origin", "", "public HTTPS origin (e.g. https://mail.example.com)")
	fs.IntVar(&port, "port", 8377, "local HTTP API port")
	fs.StringVar(&mailRoot, "mail-root", "", "maildir root directory (default: ~/.mail)")
	fs.StringVar(&stateDir, "state-dir", "", "state directory (default: ~/.local/state/unified-mail)")
	fs.StringVar(&notmuchConfig, "notmuch-config", "", "notmuch config path (default: ~/.notmuch-config)")
	fs.StringVar(&gmailOAuthClient, "gmail-oauth-client", "", "path to Google OAuth client JSON")
	fs.Var(&gmailSpecs, "gmail", "add a Gmail (Lieer) account: <email> or <name>:<email> (repeatable)")
	fs.Var(&imapSpecs, "imap", "add an IMAP account: <name>:<email>:<imap_host>:<smtp_host>[:<pass_cmd>] (repeatable)")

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
		fmt.Fprintln(stderr, "usage: mail-sync [--config <path>] init [<instance>] [--wizard|--non-interactive ...]")
		return ExitUsage
	}
	if len(pos) == 1 {
		if !instanceName.MatchString(pos[0]) {
			fmt.Fprintf(stderr, "init: invalid instance name %q (must match [a-z0-9][a-z0-9_-]*)\n", pos[0])
			return ExitUsage
		}
		if instance == "" {
			instance = pos[0]
		}
		if configPath == "" {
			configPath = a.InstanceConfig(pos[0])
		}
	}

	hasGenFlags := nonInteractive || len(gmailSpecs) > 0 || len(imapSpecs) > 0
	if !wizardMode && !hasGenFlags && configPath != "" {
		if _, err := os.Stat(configPath); err == nil {
			load := a.LoadConfig
			if load == nil {
				load = config.Load
			}
			cfg, err := load(configPath)
			if err != nil {
				fmt.Fprintln(stderr, err)
				return ExitFailed
			}
			return a.RunInit(cfg, stderr)
		}
	}

	if hasGenFlags {
		spec, err := a.buildNonInteractiveSpec(configPath, instance, displayName, publicOrigin, port, mailRoot, stateDir, notmuchConfig, gmailOAuthClient, gmailSpecs, imapSpecs, force)
		if err != nil {
			fmt.Fprintf(stderr, "init: %v\n", err)
			return ExitUsage
		}
		return a.applyWizardSpec(spec, stderr)
	}

	// Interactive wizard mode.
	spec, err := a.runInteractiveWizard(configPath, instance, displayName, publicOrigin, port, mailRoot, stateDir, notmuchConfig, gmailOAuthClient, force, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "init: %v\n", err)
		return ExitFailed
	}
	return a.applyWizardSpec(spec, stderr)
}

func (a *App) defaultInstanceName() string {
	if u, err := user.Current(); err == nil {
		clean := sanitizeSlug(u.Username)
		if clean != "" {
			return clean
		}
	}
	return "main"
}

func (a *App) buildNonInteractiveSpec(
	configPath, instance, displayName, publicOrigin string,
	port int,
	mailRoot, stateDir, notmuchConfig, gmailOAuthClient string,
	gmailSpecs, imapSpecs []string,
	force bool,
) (*wizardSpec, error) {
	if instance == "" {
		instance = a.defaultInstanceName()
	}
	if !instanceName.MatchString(instance) {
		return nil, fmt.Errorf("invalid instance name %q", instance)
	}
	if port < 1 || port > 65535 {
		return nil, fmt.Errorf("port must be between 1 and 65535 (got %d)", port)
	}
	if configPath == "" {
		configPath = a.InstanceConfig(instance)
	}
	if mailRoot == "" {
		mailRoot = filepath.Join(a.Home, ".mail")
	}
	if stateDir == "" {
		stateDir = filepath.Join(a.Home, ".local", "state", "unified-mail")
	}
	if notmuchConfig == "" {
		notmuchConfig = filepath.Join(a.Home, ".notmuch-config")
	}
	if gmailOAuthClient == "" {
		gmailOAuthClient = filepath.Join(a.Home, ".config", "unified-mail", "gmail-oauth-client.json")
	}

	var accounts []wizardAccount
	usedNames := map[string]bool{}
	for _, raw := range gmailSpecs {
		acct, err := parseGmailFlag(raw, usedNames)
		if err != nil {
			return nil, err
		}
		usedNames[acct.Name] = true
		accounts = append(accounts, acct)
	}
	for _, raw := range imapSpecs {
		acct, err := parseIMAPFlag(raw, instance, a.Home, usedNames)
		if err != nil {
			return nil, err
		}
		usedNames[acct.Name] = true
		accounts = append(accounts, acct)
	}
	if len(accounts) == 0 {
		return nil, errors.New("at least one --gmail or --imap account is required with --non-interactive")
	}

	return &wizardSpec{
		Instance:         instance,
		ConfigPath:       configPath,
		DisplayName:      displayName,
		PublicOrigin:     strings.TrimRight(strings.TrimSpace(publicOrigin), "/"),
		Port:             port,
		MailRoot:         mailRoot,
		StateDir:         stateDir,
		NotmuchConfig:    notmuchConfig,
		GmailOAuthClient: gmailOAuthClient,
		Accounts:         accounts,
		Force:            force,
	}, nil
}

func parseGmailFlag(raw string, used map[string]bool) (wizardAccount, error) {
	raw = strings.TrimSpace(raw)
	name, email := "", raw
	if idx := strings.IndexByte(raw, ':'); idx > 0 {
		name = strings.TrimSpace(raw[:idx])
		email = strings.TrimSpace(raw[idx+1:])
	}
	if !strings.Contains(email, "@") {
		return wizardAccount{}, fmt.Errorf("--gmail %q: valid email address required", raw)
	}
	if name == "" {
		name = uniqueAccountName("gmail", email, used)
	}
	if !accountSlugRe.MatchString(name) {
		return wizardAccount{}, fmt.Errorf("--gmail %q: invalid account name %q", raw, name)
	}
	if used[name] {
		return wizardAccount{}, fmt.Errorf("duplicate account name %q", name)
	}
	label := "Gmail"
	if name != "gmail" {
		label = "Gmail (" + name + ")"
	}
	return wizardAccount{
		Name:       name,
		Kind:       config.KindLieer,
		Email:      email,
		Label:      label,
		ShortLabel: name,
	}, nil
}

func parseIMAPFlag(raw, instance, home string, used map[string]bool) (wizardAccount, error) {
	parts := strings.SplitN(strings.TrimSpace(raw), ":", 5)
	if len(parts) < 4 {
		return wizardAccount{}, fmt.Errorf("--imap %q: expected <name>:<email>:<imap_host>:<smtp_host>[:<pass_cmd>]", raw)
	}
	name := strings.TrimSpace(parts[0])
	email := strings.TrimSpace(parts[1])
	imapHost := strings.TrimSpace(parts[2])
	smtpHost := strings.TrimSpace(parts[3])
	passCmd := ""
	if len(parts) == 5 {
		passCmd = strings.TrimSpace(parts[4])
	}
	if !accountSlugRe.MatchString(name) {
		return wizardAccount{}, fmt.Errorf("--imap %q: invalid account name %q", raw, name)
	}
	if used[name] {
		return wizardAccount{}, fmt.Errorf("duplicate account name %q", name)
	}
	if !strings.Contains(email, "@") {
		return wizardAccount{}, fmt.Errorf("--imap %q: valid email address required", raw)
	}
	if imapHost == "" || smtpHost == "" {
		return wizardAccount{}, fmt.Errorf("--imap %q: imap_host and smtp_host are required", raw)
	}
	passFile := ""
	if passCmd == "" {
		passFile = filepath.Join(home, ".config", "unified-mail", fmt.Sprintf("pass-%s-%s", instance, name))
		passCmd = "cat " + shellQuote(passFile)
	}
	return wizardAccount{
		Name:       name,
		Kind:       config.KindMBSync,
		Email:      email,
		Label:      titleWord(name),
		ShortLabel: name,
		IMAPHost:   imapHost,
		IMAPPort:   993,
		SMTPHost:   smtpHost,
		SMTPPort:   465,
		PassCmd:    passCmd,
		PassFile:   passFile,
	}, nil
}

func (a *App) runInteractiveWizard(
	configPath, instance, displayName, publicOrigin string,
	port int,
	mailRoot, stateDir, notmuchConfig, gmailOAuthClient string,
	force bool,
	out io.Writer,
) (*wizardSpec, error) {
	scanner := bufio.NewScanner(a.stdin())
	prompt := func(label, def string) (string, error) {
		if def != "" {
			fmt.Fprintf(out, "%s [%s]: ", label, def)
		} else {
			fmt.Fprintf(out, "%s: ", label)
		}
		if !scanner.Scan() {
			if err := scanner.Err(); err != nil {
				return "", err
			}
			return "", io.EOF
		}
		ans := strings.TrimSpace(scanner.Text())
		if ans == "" {
			return def, nil
		}
		return ans, nil
	}

	fmt.Fprintln(out, "Mail setup wizard")
	fmt.Fprintln(out, "-----------------")

	if instance == "" {
		instance = a.defaultInstanceName()
	}
	for {
		val, err := prompt("Instance name", instance)
		if err != nil {
			return nil, err
		}
		if instanceName.MatchString(val) {
			instance = val
			break
		}
		fmt.Fprintln(out, "  Use lowercase letters, digits, '-' or '_'.")
	}
	if configPath == "" {
		configPath = a.InstanceConfig(instance)
	}

	var err error
	if displayName == "" {
		displayName = titleWord(instance)
	}
	if displayName, err = prompt("Your display name (for outgoing From header)", displayName); err != nil {
		return nil, err
	}
	if publicOrigin, err = prompt("Public HTTPS origin (e.g. https://mail.example.com, blank for localhost)", publicOrigin); err != nil {
		return nil, err
	}
	for {
		val, err := prompt("Local API port", strconv.Itoa(port))
		if err != nil {
			return nil, err
		}
		p, perr := strconv.Atoi(val)
		if perr == nil && p >= 1 && p <= 65535 {
			port = p
			break
		}
		fmt.Fprintln(out, "  Enter a valid port (1-65535).")
	}
	if mailRoot == "" {
		mailRoot = filepath.Join(a.Home, ".mail")
	}
	if mailRoot, err = prompt("Maildir root directory", mailRoot); err != nil {
		return nil, err
	}
	if stateDir == "" {
		stateDir = filepath.Join(a.Home, ".local", "state", "unified-mail")
	}
	if notmuchConfig == "" {
		notmuchConfig = filepath.Join(a.Home, ".notmuch-config")
	}
	if gmailOAuthClient == "" {
		gmailOAuthClient = filepath.Join(a.Home, ".config", "unified-mail", "gmail-oauth-client.json")
	}

	var accounts []wizardAccount
	used := map[string]bool{}
	for {
		defaultKind := "gmail"
		if len(accounts) > 0 {
			defaultKind = "done"
		}
		kindStr, err := prompt("Add an account (gmail / imap / done)", defaultKind)
		if err != nil {
			return nil, err
		}
		kindStr = strings.ToLower(strings.TrimSpace(kindStr))
		if kindStr == "done" || kindStr == "d" || kindStr == "" {
			if len(accounts) == 0 {
				fmt.Fprintln(out, "  Add at least one account.")
				continue
			}
			break
		}
		switch kindStr {
		case "gmail", "g", "lieer":
			email, err := prompt("  Gmail address", "")
			if err != nil {
				return nil, err
			}
			if !strings.Contains(email, "@") {
				fmt.Fprintln(out, "  Invalid email address.")
				continue
			}
			defName := uniqueAccountName("gmail", email, used)
			name, err := prompt("  Account short name", defName)
			if err != nil {
				return nil, err
			}
			if !accountSlugRe.MatchString(name) || used[name] {
				fmt.Fprintln(out, "  Invalid or duplicate account name.")
				continue
			}
			label, err := prompt("  Display label", "Gmail")
			if err != nil {
				return nil, err
			}
			used[name] = true
			accounts = append(accounts, wizardAccount{
				Name:       name,
				Kind:       config.KindLieer,
				Email:      email,
				Label:      label,
				ShortLabel: name,
			})
		case "imap", "i", "mbsync":
			email, err := prompt("  Email address", "")
			if err != nil {
				return nil, err
			}
			if !strings.Contains(email, "@") {
				fmt.Fprintln(out, "  Invalid email address.")
				continue
			}
			domain := email[strings.IndexByte(email, '@')+1:]
			defName := uniqueAccountName(sanitizeSlug(strings.Split(domain, ".")[0]), email, used)
			name, err := prompt("  Account short name", defName)
			if err != nil {
				return nil, err
			}
			if !accountSlugRe.MatchString(name) || used[name] {
				fmt.Fprintln(out, "  Invalid or duplicate account name.")
				continue
			}
			label, err := prompt("  Display label", titleWord(name))
			if err != nil {
				return nil, err
			}
			imapHost, err := prompt("  IMAP server hostname", "imap."+domain)
			if err != nil {
				return nil, err
			}
			smtpHost, err := prompt("  SMTP server hostname", "smtp."+domain)
			if err != nil {
				return nil, err
			}
			defaultPassFile := filepath.Join(a.Home, ".config", "unified-mail", fmt.Sprintf("pass-%s-%s", instance, name))
			passCmd, err := prompt("  Password command (leave blank to read from "+defaultPassFile+")", "")
			if err != nil {
				return nil, err
			}
			passFile := ""
			if passCmd == "" {
				passFile = defaultPassFile
				passCmd = "cat " + shellQuote(passFile)
			}
			used[name] = true
			accounts = append(accounts, wizardAccount{
				Name:       name,
				Kind:       config.KindMBSync,
				Email:      email,
				Label:      label,
				ShortLabel: name,
				IMAPHost:   imapHost,
				IMAPPort:   993,
				SMTPHost:   smtpHost,
				SMTPPort:   465,
				PassCmd:    passCmd,
				PassFile:   passFile,
			})
		default:
			fmt.Fprintln(out, "  Choose 'gmail', 'imap', or 'done'.")
		}
	}

	return &wizardSpec{
		Instance:         instance,
		ConfigPath:       configPath,
		DisplayName:      displayName,
		PublicOrigin:     strings.TrimRight(strings.TrimSpace(publicOrigin), "/"),
		Port:             port,
		MailRoot:         expandTilde(mailRoot, a.Home),
		StateDir:         expandTilde(stateDir, a.Home),
		NotmuchConfig:    expandTilde(notmuchConfig, a.Home),
		GmailOAuthClient: expandTilde(gmailOAuthClient, a.Home),
		Accounts:         accounts,
		Force:            force,
	}, nil
}

func (a *App) applyWizardSpec(spec *wizardSpec, stderr io.Writer) int {
	if !spec.Force {
		if _, err := os.Stat(spec.ConfigPath); err == nil {
			fmt.Fprintf(stderr, "init: %s already exists (pass --force to overwrite)\n", spec.ConfigPath)
			return ExitFailed
		}
	}

	cfgDir := filepath.Dir(spec.ConfigPath)
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		fmt.Fprintf(stderr, "init: create config dir %s: %v\n", cfgDir, err)
		return ExitFailed
	}

	mbsyncPath := filepath.Join(cfgDir, spec.Instance+".mbsyncrc")
	msmtpPath := filepath.Join(cfgDir, spec.Instance+".msmtprc")

	var own []string
	var hasIMAP, hasGmail bool
	accountsJSON := make([]map[string]any, 0, len(spec.Accounts))
	var imapAccounts []wizardAccount

	for _, acct := range spec.Accounts {
		own = append(own, acct.Email)
		entry := map[string]any{
			"name":         acct.Name,
			"kind":         string(acct.Kind),
			"tag":          acct.Name,
			"addresses":    []string{acct.Email},
			"label":        acct.Label,
			"short_label":  acct.ShortLabel,
			"display_name": spec.DisplayName,
		}
		if acct.Kind == config.KindLieer {
			hasGmail = true
			dirName := "account." + acct.Name
			entry["lieer_dir"] = dirName
			entry["send_argv"] = []string{"gmi", "send", "-t", "-C", "{mail_root}/" + dirName}
		} else {
			hasIMAP = true
			imapAccounts = append(imapAccounts, acct)
			entry["channel"] = acct.Name
			entry["mbsync_config"] = mbsyncPath
			entry["folders"] = map[string]string{
				"inbox":   "INBOX",
				"archive": "Archive",
				"sent":    "Sent",
				"drafts":  "Drafts",
				"junk":    "Junk",
				"trash":   "Trash",
			}
			entry["send_argv"] = []string{
				"msmtp", "-C", msmtpPath, "--account=" + acct.Name,
				"--read-envelope-from", "--read-recipients",
			}
		}
		accountsJSON = append(accountsJSON, entry)
	}

	cfgPayload := map[string]any{
		"instance":              spec.Instance,
		"mail_root":             spec.MailRoot,
		"notmuch_config":        spec.NotmuchConfig,
		"state_dir":             spec.StateDir,
		"port":                  spec.Port,
		"sync_interval_seconds": config.DefaultSyncIntervalSeconds,
		"own_addresses":         own,
		"accounts":              accountsJSON,
	}
	if spec.PublicOrigin != "" {
		cfgPayload["public_origin"] = spec.PublicOrigin
	}
	if hasGmail && spec.GmailOAuthClient != "" {
		cfgPayload["gmail_oauth_client"] = spec.GmailOAuthClient
	}

	if err := atomicfile.WriteJSON(spec.ConfigPath, cfgPayload, 0o600); err != nil {
		fmt.Fprintf(stderr, "init: write %s: %v\n", spec.ConfigPath, err)
		return ExitFailed
	}
	fmt.Fprintf(stderr, "wrote %s\n", spec.ConfigPath)

	if hasIMAP {
		if err := writeIfAllowed(mbsyncPath, renderMBSyncRC(spec.MailRoot, imapAccounts), 0o600, spec.Force); err != nil {
			fmt.Fprintf(stderr, "init: write %s: %v\n", mbsyncPath, err)
			return ExitFailed
		}
		fmt.Fprintf(stderr, "wrote %s\n", mbsyncPath)
		if err := writeIfAllowed(msmtpPath, renderMSMTPRC(imapAccounts), 0o600, spec.Force); err != nil {
			fmt.Fprintf(stderr, "init: write %s: %v\n", msmtpPath, err)
			return ExitFailed
		}
		fmt.Fprintf(stderr, "wrote %s\n", msmtpPath)
		for _, acct := range imapAccounts {
			if acct.PassFile != "" {
				if _, err := os.Stat(acct.PassFile); os.IsNotExist(err) {
					if err := atomicfile.WriteFile(acct.PassFile, []byte(""), 0o600); err != nil {
						fmt.Fprintf(stderr, "init: create password file %s: %v\n", acct.PassFile, err)
						return ExitFailed
					}
					fmt.Fprintf(stderr, "created empty password file %s (mode 0600) — write your IMAP/SMTP app password here\n", acct.PassFile)
				}
			}
		}
	}

	load := a.LoadConfig
	if load == nil {
		load = config.Load
	}
	cfg, err := load(spec.ConfigPath)
	if err != nil {
		fmt.Fprintf(stderr, "init: reload generated config: %v\n", err)
		return ExitFailed
	}
	if code := a.RunInit(cfg, stderr); code != ExitOK {
		return code
	}

	fmt.Fprintln(stderr, "\nNext steps:")
	fmt.Fprintf(stderr, "  1. Check dependencies & setup:  mail-sync --config %s doctor\n", spec.ConfigPath)
	if hasGmail {
		fmt.Fprintf(stderr, "  2. Connect Gmail OAuth:         upload client JSON in Settings -> Gmail OAuth (or run mail-sync --config %s auth)\n", spec.ConfigPath)
	}
	if hasIMAP {
		fmt.Fprintf(stderr, "  2. Set IMAP/SMTP password(s) in the password file(s) listed above (mode 0600)\n")
	}
	fmt.Fprintf(stderr, "  3. Run initial sync:            mail-sync --config %s all\n", spec.ConfigPath)
	return ExitOK
}

func writeIfAllowed(path, content string, perm os.FileMode, force bool) error {
	if !force {
		if _, err := os.Stat(path); err == nil {
			return nil
		}
	}
	return atomicfile.WriteFile(path, []byte(content), perm)
}

func renderMBSyncRC(mailRoot string, accounts []wizardAccount) string {
	var b strings.Builder
	b.WriteString("# Generated by mail-sync init\n")
	for _, acct := range accounts {
		acctPath := filepath.Join(mailRoot, "account."+acct.Name)
		fmt.Fprintf(&b, "\nIMAPAccount %s\n", acct.Name)
		fmt.Fprintf(&b, "Host %s\n", acct.IMAPHost)
		fmt.Fprintf(&b, "Port %d\n", acct.IMAPPort)
		fmt.Fprintf(&b, "User %s\n", acct.Email)
		fmt.Fprintf(&b, "PassCmd %q\n", acct.PassCmd)
		b.WriteString("TLSType IMAPS\n\n")

		fmt.Fprintf(&b, "IMAPStore %s-remote\n", acct.Name)
		fmt.Fprintf(&b, "Account %s\n\n", acct.Name)

		fmt.Fprintf(&b, "MaildirStore %s-local\n", acct.Name)
		b.WriteString("SubFolders Verbatim\n")
		fmt.Fprintf(&b, "Path %s/\n", acctPath)
		fmt.Fprintf(&b, "Inbox %s/INBOX\n\n", acctPath)

		fmt.Fprintf(&b, "Channel %s\n", acct.Name)
		fmt.Fprintf(&b, "Far :%s-remote:\n", acct.Name)
		fmt.Fprintf(&b, "Near :%s-local:\n", acct.Name)
		b.WriteString("Patterns *\n")
		b.WriteString("Create Both\n")
		b.WriteString("Expunge Both\n")
		b.WriteString("SyncState *\n")
	}
	return b.String()
}

func renderMSMTPRC(accounts []wizardAccount) string {
	var b strings.Builder
	b.WriteString("# Generated by mail-sync init\n")
	b.WriteString("defaults\n")
	b.WriteString("auth           on\n")
	b.WriteString("tls            on\n")
	b.WriteString("tls_starttls   off\n")
	for _, acct := range accounts {
		fmt.Fprintf(&b, "\naccount        %s\n", acct.Name)
		fmt.Fprintf(&b, "host           %s\n", acct.SMTPHost)
		fmt.Fprintf(&b, "port           %d\n", acct.SMTPPort)
		fmt.Fprintf(&b, "from           %s\n", acct.Email)
		fmt.Fprintf(&b, "user           %s\n", acct.Email)
		fmt.Fprintf(&b, "passwordeval   %s\n", acct.PassCmd)
	}
	return b.String()
}

func sanitizeSlug(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '-' || r == '_':
			if b.Len() > 0 {
				b.WriteRune(r)
			}
		}
	}
	return b.String()
}

func uniqueAccountName(base, email string, used map[string]bool) string {
	base = sanitizeSlug(base)
	if base == "" {
		base = "account"
	}
	if !used[base] {
		return base
	}
	if local, _, ok := strings.Cut(email, "@"); ok {
		candidate := sanitizeSlug(base + "-" + local)
		if candidate != "" && !used[candidate] {
			return candidate
		}
	}
	for i := 2; ; i++ {
		candidate := fmt.Sprintf("%s-%d", base, i)
		if !used[candidate] {
			return candidate
		}
	}
}

func titleWord(s string) string {
	if s == "" {
		return ""
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func expandTilde(path, home string) string {
	if path == "~" {
		return home
	}
	if strings.HasPrefix(path, "~/") {
		return filepath.Join(home, path[2:])
	}
	return path
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
