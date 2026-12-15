// Package config loads unified-mail instance configuration.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

const EnvConfig = "UNIFIED_MAIL_CONFIG"

const (
	// DefaultSyncIntervalSeconds matches the launchd StartInterval the one-shot
	// scheduler has used, so adopting the daemon changes nothing by default.
	DefaultSyncIntervalSeconds = 120
	// MinSyncIntervalSeconds keeps a typo from turning the daemon into a busy
	// loop against the mail servers.
	MinSyncIntervalSeconds = 30
)

// Kind identifies the external synchronizer used by an account.
type Kind string

const (
	KindLieer  Kind = "lieer"
	KindMBSync Kind = "mbsync"
)

// Account is one configured mailbox account.
type Account struct {
	Name         string            `json:"name"`
	Kind         Kind              `json:"kind"`
	Tag          string            `json:"tag"`
	Addresses    []string          `json:"addresses"`
	Label        string            `json:"label,omitempty"`
	ShortLabel   string            `json:"short_label,omitempty"`
	DisplayName  string            `json:"display_name,omitempty"`
	LieerDir     string            `json:"lieer_dir,omitempty"`
	Channel      string            `json:"channel,omitempty"`
	MBSyncConfig string            `json:"mbsync_config,omitempty"`
	Folders      map[string]string `json:"folders,omitempty"`
	SendArgv     []string          `json:"send_argv,omitempty"`
	// Idle is a pointer so an omitted field differs from an explicit false: the
	// daemon watches every mbsync account unless one opts out.
	Idle           *bool  `json:"idle,omitempty"`
	PathSegment    string `json:"-"`
	baseLabel      string
	baseShortLabel string
	baseDisplay    string
}

// PendingKind names an mbsync mailbox move the API has requested and mail-sync
// has not applied yet.
type PendingKind string

const (
	PendingArchive PendingKind = "archive"
	PendingInbox   PendingKind = "inbox"
	PendingTrash   PendingKind = "trash"
	// PendingJunk moves a message into folders.junk, which is how a Migadu
	// account reports spam: the server trains on what lands in Junk.
	PendingJunk PendingKind = "junk"
)

// PendingTag returns the per-account tag carrying that request. Intent lives in
// a tag so the API never moves files: presets read the tag as an override of
// the message's folder, and mail-sync is the only process touching the maildir.
// It lives here so both internal/queries and internal/maildirmove can use it.
func PendingTag(kind PendingKind, account *Account) string {
	return "um-pending-" + string(kind) + "-" + account.Tag
}

// IdleWatched reports whether the sync daemon should hold an IMAP IDLE
// connection for this account. Lieer has no push channel, so only mbsync
// accounts are ever watched and the field is meaningless elsewhere.
func (a *Account) IdleWatched() bool {
	if a.Kind != KindMBSync {
		return false
	}
	return a.Idle == nil || *a.Idle
}

// Address returns the primary send-from address, or an empty string.
func (a *Account) Address() string {
	if len(a.Addresses) == 0 {
		return ""
	}
	return a.Addresses[0]
}

// FolderPath returns the notmuch folder value for a named mbsync folder.
func (a *Account) FolderPath(name string) string {
	folder := a.Folders[name]
	if folder == "" {
		return ""
	}
	return a.PathSegment + "/" + folder
}

// ExpandedSendArgv substitutes the absolute mail root in the send command.
func (a *Account) ExpandedSendArgv(mailRoot string) []string {
	argv := make([]string, len(a.SendArgv))
	for i, arg := range a.SendArgv {
		argv[i] = strings.ReplaceAll(arg, "{mail_root}", mailRoot)
	}
	return argv
}

func (a *Account) resetOverlay() {
	a.Label = a.baseLabel
	a.ShortLabel = a.baseShortLabel
	a.DisplayName = a.baseDisplay
}

// DefaultGmailOAuthClient is the default path for the Google OAuth client JSON
// used by Lieer accounts.
const DefaultGmailOAuthClient = "~/.config/unified-mail/gmail-oauth-client.json"

// Config describes one isolated unified-mail instance.
type Config struct {
	Instance      string `json:"instance"`
	MailRoot      string `json:"mail_root"`
	NotmuchConfig string `json:"notmuch_config"`
	StateDir      string `json:"state_dir"`
	Port          int    `json:"port"`
	// SyncIntervalSeconds is the sync daemon's periodic full-pass interval. It is
	// the floor on how stale an unwatched account can get, so it is bounded below
	// rather than left to the operator.
	SyncIntervalSeconds int        `json:"sync_interval_seconds,omitempty"`
	OwnAddresses        []string   `json:"own_addresses"`
	ContactsContainer   *string    `json:"contacts_container"`
	Accounts            []*Account `json:"accounts"`
	NativeOrigins       []string   `json:"native_origins,omitempty"`
	FirebaseCredentials string     `json:"firebase_credentials,omitempty"`
	// PushRelayURL is an optional stateless FCM push relay for self-hosters
	// using a public Android APK without their own Firebase credentials.
	PushRelayURL string `json:"push_relay_url,omitempty"`
	// GmailOAuthClient is the Google OAuth client secrets file `mail-sync-go
	// auth` hands to `gmi auth`. Lieer's built-in client is deleted, so signing
	// in without it fails with deleted_client.
	GmailOAuthClient string `json:"gmail_oauth_client,omitempty"`
	// PublicOrigin is the externally reachable HTTPS origin (e.g.
	// "https://mail.example.com") used for OAuth callback redirects.
	PublicOrigin string `json:"public_origin,omitempty"`
	// AndroidPackage is the Android application ID for OAuth App Link intents.
	AndroidPackage          string `json:"android_package,omitempty"`
	DefaultFrom             string `json:"-"`
	nativeOriginsConfigured bool
}

func (c *Config) StatusFile() string      { return filepath.Join(c.StateDir, "status.json") }
func (c *Config) SettingsFile() string    { return filepath.Join(c.StateDir, "settings.json") }
func (c *Config) PushDevicesFile() string { return filepath.Join(c.StateDir, "push-devices.json") }
func (c *Config) PushStateFile() string   { return filepath.Join(c.StateDir, "push-state.json") }
func (c *Config) VAPIDFile() string       { return filepath.Join(c.StateDir, "vapid.json") }
func (c *Config) WebPushSubscriptionsFile() string {
	return filepath.Join(c.StateDir, "web-push-subscriptions.json")
}
func (c *Config) ScreenerFile() string    { return filepath.Join(c.StateDir, "screener.json") }
func (c *Config) SnoozeFile() string      { return filepath.Join(c.StateDir, "snooze.json") }

// AccountByName finds an account without changing declaration order.
func (c *Config) AccountByName(name string) *Account {
	for _, account := range c.Accounts {
		if account.Name == name {
			return account
		}
	}
	return nil
}

// IsOwnAddress reports whether address belongs to this instance.
func (c *Config) IsOwnAddress(address string) bool {
	address = strings.ToLower(address)
	for _, own := range c.OwnAddresses {
		if address == own {
			return true
		}
	}
	return false
}

// AccountForFrom matches either an account name or an address.
func (c *Config) AccountForFrom(value string) *Account {
	if account := c.AccountByName(value); account != nil {
		return account
	}
	for _, account := range c.Accounts {
		for _, address := range account.Addresses {
			if strings.EqualFold(value, address) {
				return account
			}
		}
	}
	return nil
}

// Overlay is the mutable per-instance settings layer. Unknown fields are kept
// so older servers do not discard settings written by newer versions.
type Overlay struct {
	Accounts    map[string]AccountOverlay `json:"accounts"`
	DefaultFrom string                    `json:"default_from,omitempty"`
	// BlockedSenders is the sender blocklist. The app is its source of truth:
	// the API edits it and mail-sync screens newly indexed mail against it.
	BlockedSenders []BlockedSender            `json:"blocked_senders,omitempty"`
	Unknown        map[string]json.RawMessage `json:"-"`
}

// BlockedSender is one normalized blocklist pattern (see internal/blocklist)
// and the Unix time it was added.
type BlockedSender struct {
	Pattern   string `json:"pattern"`
	CreatedAt int64  `json:"created_at"`
}

// AccountOverlay uses pointers so absent and explicitly empty fields differ.
// Unknown fields are preserved during settings read-modify-write updates.
type AccountOverlay struct {
	Label       *string                    `json:"label,omitempty"`
	ShortLabel  *string                    `json:"short_label,omitempty"`
	DisplayName *string                    `json:"display_name,omitempty"`
	Unknown     map[string]json.RawMessage `json:"-"`
}

func (o *Overlay) UnmarshalJSON(data []byte) error {
	type knownOverlay struct {
		Accounts       map[string]AccountOverlay `json:"accounts"`
		DefaultFrom    string                    `json:"default_from,omitempty"`
		BlockedSenders []BlockedSender           `json:"blocked_senders,omitempty"`
	}
	var known knownOverlay
	if err := json.Unmarshal(data, &known); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	delete(fields, "accounts")
	delete(fields, "default_from")
	delete(fields, "blocked_senders")
	o.Accounts = known.Accounts
	o.DefaultFrom = known.DefaultFrom
	o.BlockedSenders = known.BlockedSenders
	o.Unknown = fields
	return nil
}

func (o Overlay) MarshalJSON() ([]byte, error) {
	fields := cloneRawFields(o.Unknown)
	accounts, err := json.Marshal(o.Accounts)
	if err != nil {
		return nil, err
	}
	fields["accounts"] = accounts
	if o.DefaultFrom != "" {
		value, err := json.Marshal(o.DefaultFrom)
		if err != nil {
			return nil, err
		}
		fields["default_from"] = value
	}
	if len(o.BlockedSenders) > 0 {
		value, err := json.Marshal(o.BlockedSenders)
		if err != nil {
			return nil, err
		}
		fields["blocked_senders"] = value
	}
	return json.Marshal(fields)
}

func (o *AccountOverlay) UnmarshalJSON(data []byte) error {
	type knownAccountOverlay struct {
		Label       *string `json:"label,omitempty"`
		ShortLabel  *string `json:"short_label,omitempty"`
		DisplayName *string `json:"display_name,omitempty"`
	}
	var known knownAccountOverlay
	if err := json.Unmarshal(data, &known); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	delete(fields, "label")
	delete(fields, "short_label")
	delete(fields, "display_name")
	o.Label = known.Label
	o.ShortLabel = known.ShortLabel
	o.DisplayName = known.DisplayName
	o.Unknown = fields
	return nil
}

func (o AccountOverlay) MarshalJSON() ([]byte, error) {
	fields := cloneRawFields(o.Unknown)
	for name, value := range map[string]*string{
		"label": o.Label, "short_label": o.ShortLabel, "display_name": o.DisplayName,
	} {
		if value == nil {
			continue
		}
		encoded, err := json.Marshal(*value)
		if err != nil {
			return nil, err
		}
		fields[name] = encoded
	}
	return json.Marshal(fields)
}

func (o AccountOverlay) Empty() bool {
	return o.Label == nil && o.ShortLabel == nil && o.DisplayName == nil && len(o.Unknown) == 0
}

func cloneRawFields(source map[string]json.RawMessage) map[string]json.RawMessage {
	fields := make(map[string]json.RawMessage, len(source)+2)
	for name, value := range source {
		fields[name] = value
	}
	return fields
}

// ApplyOverlay resets all accounts to static values, then applies known patches.
func (c *Config) ApplyOverlay(overlay Overlay) {
	for _, account := range c.Accounts {
		account.resetOverlay()
	}
	for name, patch := range overlay.Accounts {
		account := c.AccountByName(name)
		if account == nil {
			continue
		}
		if patch.Label != nil {
			account.Label = *patch.Label
			if account.Label == "" {
				account.Label = account.baseLabel
			}
		}
		if patch.ShortLabel != nil {
			account.ShortLabel = *patch.ShortLabel
			if account.ShortLabel == "" {
				account.ShortLabel = account.baseShortLabel
			}
		}
		if patch.DisplayName != nil {
			account.DisplayName = *patch.DisplayName
		}
	}
	c.DefaultFrom = ""
	if c.AccountByName(overlay.DefaultFrom) != nil {
		c.DefaultFrom = overlay.DefaultFrom
	}
}

// LoadOverlay returns an empty overlay when settings are absent, unreadable, or
// malformed, matching the server's boot-safe overlay behavior.
func (c *Config) LoadOverlay() Overlay {
	data, err := os.ReadFile(c.SettingsFile())
	if err != nil {
		return Overlay{}
	}
	var overlay Overlay
	if err := json.Unmarshal(data, &overlay); err != nil {
		return Overlay{}
	}
	return overlay
}

// Load reads an instance configuration from an explicit path, MAIL_CONFIG, or
// UNIFIED_MAIL_CONFIG.
func Load(path string) (*Config, error) {
	if path == "" {
		path = os.Getenv("MAIL_CONFIG")
	}
	if path == "" {
		path = os.Getenv(EnvConfig)
	}
	if path == "" {
		return nil, errors.New("no config file specified: pass --config <path>, set MAIL_CONFIG, or run `mail-sync init`")
	}
	expanded, err := expandPath(path)
	if err != nil {
		return nil, fmt.Errorf("expand config path %q: %w", path, err)
	}
	data, err := os.ReadFile(expanded)
	if err != nil {
		return nil, fmt.Errorf("cannot load config %q: %w", path, err)
	}
	return parse(data, path)
}

func parse(data []byte, source string) (*Config, error) {
	var cfg Config
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("cannot load config %q: %w", source, err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return nil, fmt.Errorf("cannot load config %q: %w", source, err)
	}
	_, cfg.nativeOriginsConfigured = fields["native_origins"]
	if err := cfg.finish(); err != nil {
		return nil, fmt.Errorf("cannot load config %q: %w", source, err)
	}
	return &cfg, nil
}

func (c *Config) finish() error {
	if c.Instance == "" || c.MailRoot == "" || c.NotmuchConfig == "" || c.StateDir == "" {
		return errors.New("instance, mail_root, notmuch_config, and state_dir are required")
	}
	var err error
	if c.MailRoot, err = expandPath(c.MailRoot); err != nil {
		return fmt.Errorf("mail_root: %w", err)
	}
	if c.NotmuchConfig, err = expandPath(c.NotmuchConfig); err != nil {
		return fmt.Errorf("notmuch_config: %w", err)
	}
	if c.StateDir, err = expandPath(c.StateDir); err != nil {
		return fmt.Errorf("state_dir: %w", err)
	}
	if c.FirebaseCredentials != "" {
		if c.FirebaseCredentials, err = expandPath(c.FirebaseCredentials); err != nil {
			return fmt.Errorf("firebase_credentials: %w", err)
		}
	}
	if c.GmailOAuthClient == "" {
		c.GmailOAuthClient = DefaultGmailOAuthClient
	}
	if c.GmailOAuthClient, err = expandPath(c.GmailOAuthClient); err != nil {
		return fmt.Errorf("gmail_oauth_client: %w", err)
	}
	c.PublicOrigin = strings.TrimRight(strings.TrimSpace(c.PublicOrigin), "/")
	c.AndroidPackage = strings.TrimSpace(c.AndroidPackage)
	c.PushRelayURL = strings.TrimRight(strings.TrimSpace(c.PushRelayURL), "/")
	if c.SyncIntervalSeconds == 0 {
		c.SyncIntervalSeconds = DefaultSyncIntervalSeconds
	}
	if c.SyncIntervalSeconds < MinSyncIntervalSeconds {
		return fmt.Errorf("sync_interval_seconds must be at least %d", MinSyncIntervalSeconds)
	}
	if !c.nativeOriginsConfigured {
		c.NativeOrigins = []string{"https://localhost", "capacitor://localhost"}
	}
	addresses := make([]string, 0, len(c.OwnAddresses))
	seenAddresses := make(map[string]struct{}, len(c.OwnAddresses))
	for _, address := range c.OwnAddresses {
		address = strings.ToLower(address)
		if _, exists := seenAddresses[address]; !exists {
			seenAddresses[address] = struct{}{}
			addresses = append(addresses, address)
		}
	}
	c.OwnAddresses = addresses

	seenNames := make(map[string]struct{}, len(c.Accounts))
	seenTags := make(map[string]struct{}, len(c.Accounts))
	for _, account := range c.Accounts {
		if account == nil || account.Name == "" || account.Tag == "" {
			return errors.New("every account requires name and tag")
		}
		if account.Name == "unified" {
			return errors.New(`account name "unified" is reserved`)
		}
		if _, ok := seenNames[account.Name]; ok {
			return fmt.Errorf("duplicate account name %q", account.Name)
		}
		seenNames[account.Name] = struct{}{}
		if _, ok := seenTags[account.Tag]; ok {
			return fmt.Errorf("duplicate account tag %q", account.Tag)
		}
		seenTags[account.Tag] = struct{}{}
		if account.Kind != KindLieer && account.Kind != KindMBSync {
			return fmt.Errorf("account %q: bad kind %q", account.Name, account.Kind)
		}
		if account.Kind == KindMBSync && account.Channel == "" {
			return fmt.Errorf("account %q: channel is required", account.Name)
		}
		if account.MBSyncConfig != "" {
			account.MBSyncConfig, err = expandPath(account.MBSyncConfig)
			if err != nil {
				return fmt.Errorf("account %q mbsync_config: %w", account.Name, err)
			}
		}
		account.PathSegment = account.LieerDir
		if account.PathSegment == "" {
			account.PathSegment = "account." + account.Name
		}
		account.baseLabel = account.Label
		if account.baseLabel == "" {
			account.baseLabel = account.Name
		}
		account.baseShortLabel = account.ShortLabel
		if account.baseShortLabel == "" {
			account.baseShortLabel = account.Name
		}
		account.baseDisplay = account.DisplayName
		account.resetOverlay()
	}
	return nil
}

func expandPath(path string) (string, error) {
	if path == "~" || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		path = filepath.Join(home, strings.TrimPrefix(path, "~/"))
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(absolute); err == nil {
		return resolved, nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		// A missing final path is normal for state directories; other failures are
		// also tolerated to match pathlib.Path.resolve(strict=False).
	}
	return filepath.Clean(absolute), nil
}
