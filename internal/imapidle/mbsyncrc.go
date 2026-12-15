package imapidle

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/satchlj/mail/internal/execenv"
)

// passCmdTimeout bounds a keychain lookup. Under launchd a denied keychain
// prompt never returns, and a watcher blocked forever would silently stop
// reconnecting.
const passCmdTimeout = 30 * time.Second

// TLSType is the transport an mbsync store asks for. Only IMAPS can be watched:
// the watcher speaks implicit TLS and deliberately has no STARTTLS path, since
// a half-implemented upgrade is worse than falling back to the ticker.
type TLSType string

const (
	TLSIMAPS    TLSType = "IMAPS"
	TLSSTARTTLS TLSType = "STARTTLS"
	TLSNone     TLSType = "None"
)

// Credentials is everything the watcher needs to reach one account's IMAP
// server. Password is deliberately a command to run rather than a string: it is
// resolved on each connect and never stored, logged, or cached on disk.
type Credentials struct {
	Host    string
	Port    int
	User    string
	TLSType TLSType
	// PassCmd is a shell command whose first stdout line is the password.
	PassCmd string
	// Pass is a literal password from the rc file, used only when PassCmd is
	// empty. mbsync supports both; neither is ever logged.
	Pass string
}

// Address returns the host:port the watcher dials.
func (c Credentials) Address() string {
	return c.Host + ":" + strconv.Itoa(c.Port)
}

// Password resolves the account password. PassCmd runs under sh with the
// daemon's environment, matching how mbsync itself invokes it under launchd,
// and only its first line is used. Errors never carry command output, because
// a failing keychain helper can echo the secret it just retrieved.
func (c Credentials) Password(ctx context.Context, env []string) (string, error) {
	if c.PassCmd == "" {
		if c.Pass == "" {
			return "", errors.New("no PassCmd or Pass configured")
		}
		return c.Pass, nil
	}
	ctx, cancel := context.WithTimeout(ctx, passCmdTimeout)
	defer cancel()
	shell, err := execenv.LookPath("sh", env)
	if err != nil {
		return "", fmt.Errorf("find sh: %w", err)
	}
	cmd := exec.CommandContext(ctx, shell, "-c", c.PassCmd)
	cmd.Args[0] = "sh"
	cmd.Env = env
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	// stderr is discarded rather than wrapped: `security` prints the item it
	// looked up, and a helper that fails after printing would leak the secret.
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", errors.New("password command timed out")
		}
		return "", fmt.Errorf("password command failed: %w", err)
	}
	password := stdout.String()
	if index := strings.IndexByte(password, '\n'); index >= 0 {
		password = password[:index]
	}
	password = strings.TrimSuffix(password, "\r")
	if password == "" {
		return "", errors.New("password command produced no output")
	}
	return password, nil
}

// rcSection is one mbsync configuration section: its type keyword, its name,
// and its options keyed by lowercased keyword.
type rcSection struct {
	kind    string
	name    string
	options map[string]string
}

// sectionKinds are the keywords that begin a new section. Anything else on a
// line is an option belonging to the section above it.
var sectionKinds = map[string]bool{
	"imapaccount":  true,
	"imapstore":    true,
	"maildirstore": true,
	"channel":      true,
	"group":        true,
}

// LoadCredentials resolves one mbsync channel to its far-side IMAP credentials.
// path is the account's mbsync_config, or $HOME/.mbsyncrc when empty. The
// caller treats every error as "no push for this account" rather than fatal.
func LoadCredentials(path, home, channel string) (Credentials, error) {
	if path == "" {
		if home == "" {
			return Credentials{}, errors.New("no mbsync config and no home directory")
		}
		path = filepath.Join(home, ".mbsyncrc")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return Credentials{}, fmt.Errorf("read mbsync config: %w", err)
	}
	return resolveCredentials(parseRC(data), channel)
}

func resolveCredentials(sections []rcSection, channel string) (Credentials, error) {
	channelSection := findSection(sections, "channel", channel)
	if channelSection == nil {
		return Credentials{}, fmt.Errorf("no Channel %q", channel)
	}
	far := channelSection.options["far"]
	if far == "" {
		// mbsync also accepts the pre-1.4 spelling for the remote side.
		far = channelSection.options["master"]
	}
	if far == "" {
		return Credentials{}, fmt.Errorf("Channel %q has no Far store", channel)
	}
	store := farStoreName(far)
	if store == "" {
		return Credentials{}, fmt.Errorf("Channel %q has an unparsable Far %q", channel, far)
	}
	storeSection := findSection(sections, "imapstore", store)
	if storeSection == nil {
		if findSection(sections, "maildirstore", store) != nil {
			return Credentials{}, fmt.Errorf("Far store %q is a MaildirStore", store)
		}
		return Credentials{}, fmt.Errorf("no IMAPStore %q", store)
	}
	// An IMAPStore either points at an IMAPAccount or carries the same options
	// inline. Inline options win, so a store can override one account field.
	options := map[string]string{}
	if account := storeSection.options["account"]; account != "" {
		accountSection := findSection(sections, "imapaccount", account)
		if accountSection == nil {
			return Credentials{}, fmt.Errorf("no IMAPAccount %q", account)
		}
		for key, value := range accountSection.options {
			options[key] = value
		}
	}
	for key, value := range storeSection.options {
		options[key] = value
	}

	credentials := Credentials{
		Host: options["host"],
		Port: 993,
		User: options["user"],
		// mbsync allows `PassCmd +"cmd"`, where the + means "keep the trailing
		// newline" and sits outside the quoting, so it is stripped first.
		PassCmd: unquote(strings.TrimPrefix(options["passcmd"], "+")),
		Pass:    options["pass"],
	}
	if credentials.Host == "" {
		return Credentials{}, fmt.Errorf("IMAPStore %q has no Host", store)
	}
	if port := options["port"]; port != "" {
		value, err := strconv.Atoi(port)
		if err != nil || value <= 0 || value > 65535 {
			return Credentials{}, fmt.Errorf("IMAPStore %q has a bad Port %q", store, port)
		}
		credentials.Port = value
	}
	credentials.TLSType = tlsType(options, credentials.Port)
	return credentials, nil
}

// tlsType reads TLSType or its legacy SSLType spelling. mbsync's own default
// depends on version and port, so an unspecified transport is only assumed to
// be implicit TLS on the IMAPS port; anything else stays unwatched.
func tlsType(options map[string]string, port int) TLSType {
	value := options["tlstype"]
	if value == "" {
		value = options["ssltype"]
	}
	switch strings.ToLower(value) {
	case "imaps":
		return TLSIMAPS
	case "starttls":
		return TLSSTARTTLS
	case "none":
		return TLSNone
	case "":
		if port == 993 {
			return TLSIMAPS
		}
		return TLSSTARTTLS
	}
	return TLSType(value)
}

// farStoreName turns `:store:path` or `:store:` into `store`.
func farStoreName(far string) string {
	far = strings.TrimPrefix(far, ":")
	if index := strings.IndexByte(far, ':'); index >= 0 {
		far = far[:index]
	}
	return strings.TrimSpace(far)
}

func findSection(sections []rcSection, kind, name string) *rcSection {
	for i := range sections {
		if sections[i].kind == kind && sections[i].name == name {
			return &sections[i]
		}
	}
	return nil
}

// parseRC splits an mbsyncrc into sections. It is deliberately forgiving:
// unknown keywords, stray indentation, and options before the first section are
// all ignored rather than refused, because this parser only has to find four
// fields in a file mbsync itself already accepts.
func parseRC(data []byte) []rcSection {
	var sections []rcSection
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		keyword, value := splitOption(line)
		lowered := strings.ToLower(keyword)
		if sectionKinds[lowered] {
			sections = append(sections, rcSection{kind: lowered, name: value, options: map[string]string{}})
			continue
		}
		if len(sections) == 0 {
			continue
		}
		sections[len(sections)-1].options[lowered] = value
	}
	return sections
}

// splitOption separates a keyword from its value and unquotes the value.
func splitOption(line string) (keyword, value string) {
	index := strings.IndexAny(line, " \t")
	if index < 0 {
		return line, ""
	}
	return line[:index], unquote(strings.TrimSpace(line[index+1:]))
}

// unquote removes mbsync's double quoting, in which a backslash escapes the
// next character. An unterminated quote is returned as written.
func unquote(value string) string {
	if len(value) < 2 || value[0] != '"' {
		return value
	}
	var out strings.Builder
	for i := 1; i < len(value); i++ {
		switch value[i] {
		case '\\':
			if i+1 < len(value) {
				i++
				out.WriteByte(value[i])
			}
		case '"':
			return out.String()
		default:
			out.WriteByte(value[i])
		}
	}
	return value
}
