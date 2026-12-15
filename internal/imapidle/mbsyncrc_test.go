package imapidle

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/satchlj/mail/internal/config"
)

func TestResolveCredentialsFromRCVariants(t *testing.T) {
	tests := []struct {
		name    string
		rc      string
		channel string
		want    Credentials
		wantErr string
	}{
		{
			name: "account indirection",
			rc: `IMAPAccount work
Host imap.example.test
Port 993
User person@example.test
PassCmd "security find-generic-password -w"
TLSType IMAPS

IMAPStore work-remote
Account work

Channel work
Far :work-remote:
Near :work-local:
`,
			channel: "work",
			want: Credentials{Host: "imap.example.test", Port: 993, User: "person@example.test",
				PassCmd: "security find-generic-password -w", TLSType: TLSIMAPS},
		},
		{
			name: "inline store without an account section",
			rc: `IMAPStore solo
Host imap.example.test
User solo@example.test
Pass literal
SSLType IMAPS

Channel solo
Far :solo:
`,
			channel: "solo",
			want: Credentials{Host: "imap.example.test", Port: 993, User: "solo@example.test",
				Pass: "literal", TLSType: TLSIMAPS},
		},
		{
			name: "store options override the account",
			rc: `IMAPAccount base
Host imap.example.test
Port 143
User base@example.test
PassCmd +"echo secret"
SSLType STARTTLS

IMAPStore override
Account base
Port 993
TLSType IMAPS

Channel override
Far :override:remote/path
`,
			channel: "override",
			// The leading + on PassCmd is mbsync's "do not strip the newline"
			// marker and is not part of the command.
			want: Credentials{Host: "imap.example.test", Port: 993, User: "base@example.test",
				PassCmd: "echo secret", TLSType: TLSIMAPS},
		},
		{
			name: "lowercase keywords and a quoted value with an escape",
			rc: `imapstore odd
host imap.example.test
user "person \"q\" example"
passcmd "printf 'x'"
tlstype imaps

channel odd
far :odd:
`,
			channel: "odd",
			want: Credentials{Host: "imap.example.test", Port: 993, User: `person "q" example`,
				PassCmd: "printf 'x'", TLSType: TLSIMAPS},
		},
		{
			name: "port 143 without a TLSType is not implicit TLS",
			rc: `IMAPStore plain
Host imap.example.test
Port 143
User plain@example.test
Pass p

Channel plain
Far :plain:
`,
			channel: "plain",
			want: Credentials{Host: "imap.example.test", Port: 143, User: "plain@example.test",
				Pass: "p", TLSType: TLSSTARTTLS},
		},
		{
			name:    "missing channel",
			rc:      "IMAPStore x\nHost h\n",
			channel: "nope",
			wantErr: `no Channel "nope"`,
		},
		{
			name:    "channel pointing at a maildir store",
			rc:      "MaildirStore local\nPath /tmp/m\n\nChannel c\nFar :local:\n",
			channel: "c",
			wantErr: `Far store "local" is a MaildirStore`,
		},
		{
			name:    "store with no host",
			rc:      "IMAPStore s\nUser u\n\nChannel c\nFar :s:\n",
			channel: "c",
			wantErr: `IMAPStore "s" has no Host`,
		},
		{
			name:    "account section missing",
			rc:      "IMAPStore s\nAccount gone\n\nChannel c\nFar :s:\n",
			channel: "c",
			wantErr: `no IMAPAccount "gone"`,
		},
		{
			name:    "channel without a far side",
			rc:      "Channel c\nNear :local:\n",
			channel: "c",
			wantErr: `Channel "c" has no Far store`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveCredentials(parseRC([]byte(tc.rc)), tc.channel)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("credentials = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestMultiChannelRCResolves verifies parsing a multi-channel mbsyncrc with
// quoted PassCmd values.
func TestMultiChannelRCResolves(t *testing.T) {
	const sample = `
IMAPAccount work
Host imap.example.com
Port 993
User alice@work.example
PassCmd "cat '/etc/secrets/work'"
TLSType IMAPS

IMAPStore work-remote
Account work

MaildirStore work-local
Path ~/.mail/account.work/
Inbox ~/.mail/account.work/INBOX

Channel work
Far :work-remote:
Near :work-local:

IMAPAccount personal
Host imap.example.org
Port 993
User alice@example.org
PassCmd "cat '/etc/secrets/personal'"
TLSType IMAPS

IMAPStore personal-remote
Account personal

MaildirStore personal-local
Path ~/.mail/account.personal/
Inbox ~/.mail/account.personal/INBOX

Channel personal
Far :personal-remote:
Near :personal-local:
`
	sections := parseRC([]byte(sample))
	tests := []struct{ channel, host, user, passCmd string }{
		{"work", "imap.example.com", "alice@work.example", "cat '/etc/secrets/work'"},
		{"personal", "imap.example.org", "alice@example.org", "cat '/etc/secrets/personal'"},
	}
	for _, tc := range tests {
		t.Run(tc.channel, func(t *testing.T) {
			got, err := resolveCredentials(sections, tc.channel)
			if err != nil {
				t.Fatal(err)
			}
			if got.Host != tc.host || got.Port != 993 || got.User != tc.user || got.TLSType != TLSIMAPS {
				t.Fatalf("credentials = %+v", got)
			}
			if got.PassCmd != tc.passCmd {
				t.Fatalf("PassCmd = %q", got.PassCmd)
			}
		})
	}
}

func TestLoadCredentialsUsesHomeFallbackAndReportsMissingFiles(t *testing.T) {
	home := t.TempDir()
	rc := "IMAPStore s\nHost h\nUser u\nPass p\nTLSType IMAPS\n\nChannel c\nFar :s:\n"
	if err := os.WriteFile(filepath.Join(home, ".mbsyncrc"), []byte(rc), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := LoadCredentials("", home, "c")
	if err != nil || got.Host != "h" {
		t.Fatalf("credentials = %+v err=%v", got, err)
	}
	if _, err := LoadCredentials(filepath.Join(home, "absent"), home, "c"); err == nil {
		t.Fatal("expected a read error for a missing rc file")
	}
}

func TestPasswordTakesTheFirstLineAndHidesOutputOnFailure(t *testing.T) {
	env := []string{"PATH=/usr/bin:/bin"}
	got, err := (Credentials{PassCmd: "printf 'top-secret\\ntrailing junk\\n'"}).Password(context.Background(), env)
	if err != nil || got != "top-secret" {
		t.Fatalf("password = %q err=%v", got, err)
	}
	if got, err := (Credentials{Pass: "literal"}).Password(context.Background(), env); err != nil || got != "literal" {
		t.Fatalf("literal password = %q err=%v", got, err)
	}
	// A helper that prints the secret and then fails must not leak it.
	_, err = (Credentials{PassCmd: "printf 'leaked-secret\\n'; exit 3"}).Password(context.Background(), env)
	if err == nil {
		t.Fatal("expected a failure")
	}
	if strings.Contains(err.Error(), "leaked-secret") {
		t.Fatalf("error leaked the command output: %v", err)
	}
	if _, err := (Credentials{}).Password(context.Background(), env); err == nil {
		t.Fatal("expected an error with neither PassCmd nor Pass")
	}
}

func TestNewRejectsUnwatchableAccounts(t *testing.T) {
	home := t.TempDir()
	write := func(name, body string) string {
		path := filepath.Join(home, name)
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	starttls := write("starttls", "IMAPStore s\nHost h\nUser u\nPass p\nTLSType STARTTLS\n\nChannel c\nFar :s:\n")
	good := write("good", "IMAPStore s\nHost h\nUser u\nPass p\nTLSType IMAPS\n\nChannel c\nFar :s:\n")
	disabled := false
	tests := []struct {
		name    string
		account *config.Account
		reason  string
	}{
		{name: "starttls", account: mbsyncAccount("a", starttls, nil), reason: "not implicit TLS"},
		{name: "idle off", account: mbsyncAccount("b", good, &disabled), reason: "idle disabled"},
		{name: "unreadable rc", account: mbsyncAccount("c", filepath.Join(home, "gone"), nil), reason: "read mbsync config"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := New(tc.account, home, nil, nil); err == nil || !strings.Contains(err.Error(), tc.reason) {
				t.Fatalf("error = %v, want %q", err, tc.reason)
			}
		})
	}
	watcher, err := New(mbsyncAccount("d", good, nil), home, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if watcher.Name() != "d" || watcher.Inbox != "INBOX" || watcher.Credentials.Host != "h" {
		t.Fatalf("watcher = %+v", watcher)
	}
}

func mbsyncAccount(name, rc string, idle *bool) *config.Account {
	return &config.Account{Name: name, Kind: config.KindMBSync, Tag: name, Channel: "c", MBSyncConfig: rc, Idle: idle}
}
