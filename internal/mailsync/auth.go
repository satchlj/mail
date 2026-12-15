package mailsync

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/satchlj/mail/internal/config"
)

// AuthCommand signs Lieer accounts in to Google again.
const AuthCommand = "auth"

// instanceName matches an instance's name, as in ~/.config/unified-mail/<name>.json.
var instanceName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*$`)

// InstanceConfig is the config file of the named instance.
func (a *App) InstanceConfig(name string) string {
	return filepath.Join(a.Home, ".config", "unified-mail", name+".json")
}

// lieerCredentials is where gmi keeps an account's OAuth tokens.
const lieerCredentials = ".credentials.gmailieer.json"

// runInteractive runs argv attached to the terminal, so gmi can open the
// browser and print its sign-in link.
func runInteractive(ctx context.Context, argv []string, dir string, env []string) error {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir, cmd.Env = dir, env
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

// callbackPort is where gmi's sign-in (google_auth_oauthlib's
// run_local_server) waits for Google's redirect.
const callbackPort = 8080

// callbackPortFree reports whether gmi could bind the callback port now.
// google_auth_oauthlib binds without SO_REUSEADDR, so the previous account's
// sign-in socket blocks it until its TIME_WAIT ends; net.Listen would set
// SO_REUSEADDR and miss that, so this probes with a raw socket.
func callbackPortFree() bool {
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
	if err != nil {
		return true
	}
	defer syscall.Close(fd)
	return syscall.Bind(fd, &syscall.SockaddrInet4{Port: callbackPort, Addr: [4]byte{127, 0, 0, 1}}) == nil
}

// waitForCallbackPort waits up to two minutes for the callback port.
func waitForCallbackPort(ctx context.Context, stderr io.Writer) {
	if callbackPortFree() {
		return
	}
	fmt.Fprintf(stderr, "Waiting for port %d (held by the last sign-in or another gmi auth)...\n", callbackPort)
	deadline := time.Now().Add(2 * time.Minute)
	for time.Now().Before(deadline) && ctx.Err() == nil {
		time.Sleep(time.Second)
		if callbackPortFree() {
			return
		}
	}
	fmt.Fprintf(stderr, "Port %d is still in use; check `lsof -nP -iTCP:%d`.\n", callbackPort, callbackPort)
}

// AuthArgv is the gmi command that replaces an account's tokens using the
// instance's OAuth client.
func AuthArgv(cfg *config.Config) []string {
	return []string{"gmi", "auth", "--force", "-c", cfg.GmailOAuthClient}
}

// RunAuth signs in target, a Lieer account name, or every Lieer account when
// target is empty. One account failing does not stop the others.
func (a *App) RunAuth(ctx context.Context, cfg *config.Config, target string, stderr io.Writer) int {
	var accounts []*config.Account
	var names []string
	for _, account := range cfg.Accounts {
		if account.Kind == config.KindLieer {
			names = append(names, account.Name)
			if target == "" || target == account.Name {
				accounts = append(accounts, account)
			}
		}
	}
	if len(accounts) == 0 {
		fmt.Fprintf(stderr, "usage: mail-sync auth %s [%s]\n", cfg.Instance, strings.Join(names, "|"))
		return ExitUsage
	}
	if _, err := os.Stat(cfg.GmailOAuthClient); err != nil {
		fmt.Fprintf(stderr, "Gmail OAuth client file %s: %v\n"+
			"Download your Google OAuth Desktop client JSON from Google Cloud Console "+
			"(Google Auth Platform > Clients), or set gmail_oauth_client in your config.\n",
			cfg.GmailOAuthClient, err)
		return ExitFailed
	}
	run := a.AuthRun
	if run == nil {
		run = func(ctx context.Context, argv []string, dir string, env []string) error {
			waitForCallbackPort(ctx, stderr)
			return runInteractive(ctx, argv, dir, env)
		}
	}
	env := a.Environment(cfg)
	failed := false
	for _, account := range accounts {
		dir := filepath.Join(cfg.MailRoot, account.PathSegment)
		fmt.Fprintf(stderr, "Signing in %s (%s)\n", account.Name, strings.Join(account.Addresses, ", "))
		if err := run(ctx, AuthArgv(cfg), dir, env); err != nil {
			fmt.Fprintf(stderr, "%s: sign-in failed: %v\n", account.Name, err)
			failed = true
			continue
		}
		// gmi writes tokens with the default umask; keep them to this user.
		if err := os.Chmod(filepath.Join(dir, lieerCredentials), 0o600); err != nil && !errors.Is(err, fs.ErrNotExist) {
			fmt.Fprintf(stderr, "%s: restrict token file: %v\n", account.Name, err)
		}
		fmt.Fprintf(stderr, "%s: signed in\n", account.Name)
	}
	if failed {
		return ExitFailed
	}
	return ExitOK
}
