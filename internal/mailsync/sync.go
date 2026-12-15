// Package mailsync implements the config-driven mail-sync command.
package mailsync

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/satchlj/mail/internal/config"
	"github.com/satchlj/mail/internal/flock"
	"github.com/satchlj/mail/internal/maildirmove"
	"github.com/satchlj/mail/internal/notmuch"
	"github.com/satchlj/mail/internal/procrun"
	"github.com/satchlj/mail/internal/push"
	"github.com/satchlj/mail/internal/syncstate"
)

const (
	ExitOK       = 0
	ExitFailed   = 1
	ExitUsage    = 2
	ExitTempFail = 75
)

// Notifier is the push hook boundary. It is called after status.json has been
// updated, only when the unconditional notmuch new completed successfully, and
// before the account outcome is appended to sync.log. Implementations must treat
// notification delivery as best effort.
type Notifier interface {
	NotifyNewMessages(context.Context, *config.Config, []string, *int, *int) error
}

// NoopNotifier is available for tests and deployments that explicitly disable push.
type NoopNotifier struct{}

func (NoopNotifier) NotifyNewMessages(context.Context, *config.Config, []string, *int, *int) error {
	return nil
}

type pushNotifier struct{}

func (pushNotifier) NotifyNewMessages(ctx context.Context, cfg *config.Config, env []string, beforeRevision, currentRevision *int) error {
	return push.NewNotifier(cfg, env).NotifyNewMessages(ctx, cfg, env, beforeRevision, currentRevision)
}

// CommandRunner is implemented by procrun.Runner and fakes in tests.
type CommandRunner interface {
	Run(context.Context, []string, string, []string, io.Writer) procrun.Result
}

// App contains command dependencies and test seams.
type App struct {
	Home       string
	BaseEnv    []string
	Stdin      io.Reader
	Stdout     io.Writer
	Runner     CommandRunner
	Notifier   Notifier
	Now        func() time.Time
	LoadConfig func(string) (*config.Config, error)
	Revision   func(context.Context, []string) *int
	// Mover applies pending mailbox intent before the network sync. A nil Mover
	// skips that phase, which is what the command-level tests want.
	Mover func(context.Context, *config.Config, []string) (map[string]bool, error)
	// Screener reports newly indexed mail from blocked senders as spam and says
	// whether it changed the account. A nil Screener skips that phase.
	Screener func(context.Context, *config.Config, *config.Account, []string) (bool, error)
	// Waker unarchives snoozed mail due at the given time and reports the
	// accounts it changed. A nil Waker skips that phase.
	Waker func(context.Context, *config.Config, []string, time.Time) (map[string]bool, error)
	// AuthRun runs `gmi auth` for one account attached to the terminal. A nil
	// AuthRun runs it for real.
	AuthRun func(ctx context.Context, argv []string, dir string, env []string) error
}

// NewApp returns the production command implementation.
func NewApp() (*App, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("find home directory: %w", err)
	}
	app := &App{
		Home:       home,
		BaseEnv:    os.Environ(),
		Stdin:      os.Stdin,
		Stdout:     os.Stdout,
		Runner:     procrun.Runner{Timeout: 15 * time.Minute, Grace: 10 * time.Second},
		Notifier:   pushNotifier{},
		Now:        time.Now,
		LoadConfig: config.Load,
		Mover: func(ctx context.Context, cfg *config.Config, env []string) (map[string]bool, error) {
			return maildirmove.Run(ctx, notmuch.NewClient(cfg.NotmuchConfig, env), cfg)
		},
		Screener: func(ctx context.Context, cfg *config.Config, account *config.Account, env []string) (bool, error) {
			return Screen(ctx, notmuch.NewClient(cfg.NotmuchConfig, env), cfg, account)
		},
		Waker: func(ctx context.Context, cfg *config.Config, env []string, now time.Time) (map[string]bool, error) {
			return Wake(ctx, notmuch.NewClient(cfg.NotmuchConfig, env), cfg, now)
		},
	}
	app.Revision = app.notmuchRevision
	return app, nil
}

// DrainCommand applies and clears pending mailbox intent without any network
// work. Rollback to another implementation runs it so no pending tag is left
// behind for a mover that will never come.
const DrainCommand = "drain"

// DaemonCommand runs the long-lived scheduler in place of launchd's interval.
const DaemonCommand = "daemon"

// Environment returns the child environment every phase of a pass uses.
func (a *App) Environment(cfg *config.Config) []string {
	return BuildEnvironment(a.BaseEnv, a.Home, cfg.NotmuchConfig)
}

const (
	// mutationLockWait bounds how long a phase waits for the lock the API takes
	// for a mutation. A mutation holds it for a notmuch call or two, so a longer
	// wait means it is stuck rather than contended.
	mutationLockWait = 60 * time.Second
	mutationLockPoll = 50 * time.Millisecond
)

// Run parses CLI arguments, acquires the run lock, and runs selected accounts
// in declaration order.
func (a *App) Run(ctx context.Context, args []string, stderr io.Writer) int {
	configPath, target, rest, ok := parseArgs(args)
	if !ok {
		fmt.Fprintln(stderr, "usage: mail-sync [--config <path>] [<account>|all|drain|daemon|init|doctor]\n       mail-sync auth <instance> [<account>]\n       mail-sync init [<instance>] [--wizard|--non-interactive ...]\n       mail-sync doctor [--json] [--strict] [<instance>]")
		return ExitUsage
	}
	if target == InitCommand {
		return a.handleInit(configPath, rest, stderr)
	}
	if target == DoctorCommand {
		return a.handleDoctor(ctx, configPath, rest, stderr)
	}
	authAccount := ""
	if target == AuthCommand {
		// `<cmd> <instance>` names the instance instead of a --config path.
		if configPath == "" {
			if len(rest) == 0 || !instanceName.MatchString(rest[0]) {
				fmt.Fprintln(stderr, "usage: mail-sync auth <instance> [<account>]   (reads ~/.config/unified-mail/<instance>.json)")
				return ExitUsage
			}
			configPath, rest = a.InstanceConfig(rest[0]), rest[1:]
		}
		if len(rest) > 1 {
			fmt.Fprintln(stderr, "usage: mail-sync auth <instance> [<account>]")
			return ExitUsage
		}
		if len(rest) == 1 {
			authAccount = rest[0]
		}
	}
	load := a.LoadConfig
	if load == nil {
		load = config.Load
	}
	cfg, err := load(configPath)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return ExitFailed
	}
	if target == AuthCommand {
		return a.RunAuth(ctx, cfg, authAccount, stderr)
	}

	names := make([]string, len(cfg.Accounts))
	for i, candidate := range cfg.Accounts {
		names[i] = candidate.Name
	}
	if target != "all" && target != DrainCommand && target != DaemonCommand && cfg.AccountByName(target) == nil {
		fmt.Fprintf(stderr, "usage: mail-sync [--config <path>] [%s|all|drain|daemon]\n", strings.Join(names, "|"))
		return ExitUsage
	}
	if target == DaemonCommand {
		return a.RunDaemon(ctx, cfg, stderr)
	}
	return a.RunOnce(ctx, cfg, target, stderr)
}

// RunOnce performs exactly one pass over target, which is an account name,
// "all", or DrainCommand. It is the whole body of the one-shot command and the
// unit of work the daemon schedules, so both take sync.lock the same way and a
// daemon pass is indistinguishable from a launchd or API-spawned one.
func (a *App) RunOnce(ctx context.Context, cfg *config.Config, target string, stderr io.Writer) int {
	if err := os.MkdirAll(cfg.StateDir, 0o755); err != nil {
		fmt.Fprintln(stderr, err)
		return ExitFailed
	}
	// One runner at a time. The lock the API shares is taken and released around
	// each local phase below instead of being held across the network.
	runLock, acquired, err := flock.TryExclusive(filepath.Join(cfg.StateDir, "sync.lock"))
	if err != nil {
		fmt.Fprintln(stderr, err)
		return ExitFailed
	}
	if !acquired {
		return ExitTempFail
	}
	defer runLock.Close()

	env := a.Environment(cfg)
	if target == DrainCommand {
		if err := a.drain(ctx, cfg, env); err != nil {
			fmt.Fprintln(stderr, err)
			return ExitFailed
		}
		return ExitOK
	}

	failed := false
	beforeRevision, moved, err := a.applyPending(ctx, cfg, env)
	if err != nil {
		// A mover failure must not also stop mail from arriving; the next run
		// reapplies the same intent from the same tags.
		fmt.Fprintln(stderr, err)
		failed = true
	}
	selected := make([]*config.Account, 0, len(cfg.Accounts))
	for _, candidate := range cfg.Accounts {
		// An account whose maildir the mover changed has to push those moves,
		// even when this run was asked for a different account.
		if target == "all" || candidate.Name == target || moved[candidate.Name] {
			selected = append(selected, candidate)
		}
	}
	for _, selectedAccount := range selected {
		if ctx.Err() != nil {
			failed = true
			break
		}
		code, nextRevision, err := a.syncAccount(ctx, cfg, selectedAccount, env, beforeRevision)
		if nextRevision != nil {
			beforeRevision = nextRevision
		}
		if err != nil {
			fmt.Fprintln(stderr, err)
		}
		if code != 0 || err != nil {
			failed = true
		}
		if ctx.Err() != nil {
			failed = true
			break
		}
	}
	if failed {
		return ExitFailed
	}
	return ExitOK
}

// applyPending wakes due snoozes and runs the mover for every mbsync account
// under the shared lock. A wake failure, like a mover failure, is reported
// without stopping the other phase or the sync; the accounts either changed
// still join the run.
func (a *App) applyPending(ctx context.Context, cfg *config.Config, env []string) (*int, map[string]bool, error) {
	lock, err := a.lockMutations(ctx, cfg)
	if err != nil {
		return nil, nil, err
	}
	defer lock.Close()
	// Wake before reading the revision: a snoozed message coming back is the
	// user's own mail returning, not new mail, so its tag change must fall
	// outside this run's push window. It runs before the mover so the mbsync
	// files it marks go back to INBOX in this same pass.
	var wakeErr error
	moved := map[string]bool{}
	if a.Waker != nil {
		var changed map[string]bool
		if changed, wakeErr = a.Waker(ctx, cfg, env, a.now()); wakeErr != nil {
			wakeErr = fmt.Errorf("wake snoozed mail: %w", wakeErr)
		}
		for name, accountChanged := range changed {
			moved[name] = moved[name] || accountChanged
		}
	}
	// Read the revision before the mover's notmuch new, so mail that index
	// picks up for the first time is still inside this run's push window.
	before := a.revision()(ctx, env)
	if a.Mover == nil {
		return before, moved, wakeErr
	}
	applied, err := a.Mover(ctx, cfg, env)
	for name, accountMoved := range applied {
		moved[name] = moved[name] || accountMoved
	}
	return before, moved, errors.Join(wakeErr, err)
}

func (a *App) drain(ctx context.Context, cfg *config.Config, env []string) error {
	lock, err := a.lockMutations(ctx, cfg)
	if err != nil {
		return err
	}
	defer lock.Close()
	if a.Mover == nil {
		return nil
	}
	_, err = a.Mover(ctx, cfg, env)
	return err
}

// lockMutations takes the lock the API holds for the duration of a mutation.
func (a *App) lockMutations(ctx context.Context, cfg *config.Config) (*flock.Lock, error) {
	path := filepath.Join(cfg.StateDir, "lock")
	lock, acquired, err := flock.WaitExclusiveContext(ctx, path, mutationLockWait, mutationLockPoll)
	if err != nil {
		return nil, err
	}
	if !acquired {
		return nil, fmt.Errorf("%s is still held after %s", path, mutationLockWait)
	}
	return lock, nil
}

func parseArgs(args []string) (configPath, target string, rest []string, ok bool) {
	if len(args) > 0 && args[0] == "--config" {
		if len(args) < 2 {
			return "", "", nil, false
		}
		configPath = args[1]
		args = args[2:]
	}
	target = "all"
	if len(args) > 0 {
		target, rest = args[0], args[1:]
	}
	return configPath, target, rest, true
}

// BuildEnvironment preserves base while ensuring ~/.local/bin and standard
// tool directories are on PATH and NOTMUCH_CONFIG targets this instance.
func BuildEnvironment(base []string, home, notmuchConfig string) []string {
	var dirs []string
	seen := make(map[string]struct{})
	add := func(dir string) {
		if dir == "" {
			return
		}
		if _, ok := seen[dir]; ok {
			return
		}
		seen[dir] = struct{}{}
		dirs = append(dirs, dir)
	}
	add(filepath.Join(home, ".local", "bin"))
	add("/usr/local/bin")
	add("/opt/homebrew/bin")
	for _, item := range base {
		if value, ok := strings.CutPrefix(item, "PATH="); ok {
			for _, dir := range filepath.SplitList(value) {
				add(dir)
			}
		}
	}
	add("/usr/bin")
	add("/bin")
	env := setEnv(base, "PATH", strings.Join(dirs, string(os.PathListSeparator)))
	return setEnv(env, "NOTMUCH_CONFIG", notmuchConfig)
}

func setEnv(base []string, key, value string) []string {
	prefix := key + "="
	result := make([]string, 0, len(base)+1)
	for _, item := range base {
		if !strings.HasPrefix(item, prefix) {
			result = append(result, item)
		}
	}
	return append(result, prefix+value)
}

// AccountCommand returns the sync argv and working directory for an account.
// mbsync is resolved via PATH (which puts ~/.local/bin first, so local patched
// builds take precedence over system packages on both macOS and Linux).
func AccountCommand(home string, cfg *config.Config, account *config.Account) ([]string, string) {
	if account.Kind == config.KindLieer {
		return []string{"gmi", "sync"}, filepath.Join(cfg.MailRoot, account.PathSegment)
	}
	argv := []string{"mbsync"}
	if account.MBSyncConfig != "" {
		argv = append(argv, "-c", account.MBSyncConfig)
	}
	argv = append(argv, account.Channel)
	return argv, home
}

func (a *App) syncAccount(ctx context.Context, cfg *config.Config, account *config.Account, env []string, beforeRevision *int) (int, *int, error) {
	now := a.Now
	if now == nil {
		now = time.Now
	}
	started := now()
	argv, cwd := AccountCommand(a.Home, cfg, account)
	output, err := syncstate.OpenAccountLog(cfg.StateDir, account.Name)
	if err != nil {
		return ExitFailed, nil, err
	}

	runner := a.Runner
	if runner == nil {
		runner = procrun.Runner{Timeout: 15 * time.Minute, Grace: 10 * time.Second}
	}
	// Both closes below are also the panic path. Under the one-shot a panic ends
	// the process and the kernel cleans up, but the daemon keeps running, and a
	// leaked mutation lock would stall every later pass for its whole lifetime.
	// Close on both is idempotent, so the explicit closes still report first.
	defer output.Close()
	var lock *flock.Lock
	if account.Kind == config.KindLieer {
		// gmi pushes local tag changes and pulls Gmail's in one command, so
		// releasing the lock across it would let the pull overwrite a tag a
		// mutation set while the run was in flight.
		if lock, err = a.lockMutations(ctx, cfg); err != nil {
			_ = output.Close()
			return ExitFailed, nil, err
		}
		defer lock.Close()
	}
	accountResult := runner.Run(ctx, argv, cwd, env, output)
	if lock == nil {
		// mbsync is the long, network-bound half and only rewrites its own
		// maildir, so mutations run alongside it and wait only for the index.
		if lock, err = a.lockMutations(ctx, cfg); err != nil {
			_ = output.Close()
			return ExitFailed, nil, err
		}
	}
	defer lock.Close()
	// This is intentionally unconditional: an account command can make partial
	// filesystem progress before failing, and those changes must still be indexed.
	newResult := runner.Run(ctx, []string{"notmuch", "new"}, a.Home, env, output)
	var screenErr error
	if newResult.Code == 0 && a.Screener != nil {
		// Still under the mutation lock and before the notifier, so nothing can
		// announce or act on blocked mail before it is reported as spam.
		var screened bool
		screened, screenErr = a.Screener(ctx, cfg, account, env)
		if screenErr != nil {
			screenErr = fmt.Errorf("%s: screen blocked senders: %w", account.Name, screenErr)
			fmt.Fprintln(output, screenErr)
		}
		if screened && account.Kind == config.KindLieer {
			// The spam label would otherwise wait a whole interval for the next
			// gmi sync. A failed push is not lost: that sync pushes it anyway.
			runner.Run(ctx, []string{"gmi", "push"}, cwd, env, output)
		}
	}
	closeErr := output.Close()

	effectiveResult := accountResult
	if effectiveResult.Code == 0 {
		effectiveResult = newResult
	}
	code := effectiveResult.Code
	duration := math.Round(now().Sub(started).Seconds()*10) / 10
	result := syncstate.Result{
		LastAttempt:  started.Unix(),
		LastExit:     code,
		LastDuration: duration,
	}
	if code == 0 {
		success := started.Unix()
		result.LastSuccess = &success
	}
	if err := syncstate.Update(cfg.StatusFile(), account.Name, result); err != nil {
		return code, nil, err
	}

	var currentRevision *int
	if newResult.Code == 0 && screenErr == nil {
		currentRevision = a.revision()(ctx, env)
	}
	// Release the mutation lock before external push fanout so slow FCM/WebPush
	// HTTP requests never block API mutations (archive/reply/delete/read).
	lockErr := lock.Close()

	// Timing is part of the boundary contract: index first, persist status next,
	// then notify. Push errors never change the mailbox sync result. A failed
	// screen skips notifying, since it may have left blocked mail in the inbox;
	// its revision cursor did not move, so the next pass screens that mail again.
	if newResult.Code == 0 && screenErr == nil {
		notifier := a.Notifier
		if notifier == nil {
			notifier = NoopNotifier{}
		}
		_ = notifier.NotifyNewMessages(ctx, cfg, env, beforeRevision, currentRevision)
	}

	outcome := "ok"
	if code == -1 && effectiveResult.TimedOut {
		outcome = "timeout"
	} else if code == -1 {
		outcome = "canceled"
	} else if code != 0 {
		outcome = "exit " + strconv.Itoa(code)
	}
	logErr := syncstate.AppendLog(cfg.StateDir,
		fmt.Sprintf("%s %s %.1fs", account.Name, outcome, duration), now())
	if closeErr != nil {
		return code, currentRevision, closeErr
	}
	if logErr != nil {
		return code, currentRevision, logErr
	}
	if screenErr != nil {
		return code, currentRevision, screenErr
	}
	return code, currentRevision, lockErr
}

func (a *App) now() time.Time {
	if a.Now == nil {
		return time.Now()
	}
	return a.Now()
}

func (a *App) stdin() io.Reader {
	if a.Stdin == nil {
		return os.Stdin
	}
	return a.Stdin
}

func (a *App) stdout() io.Writer {
	if a.Stdout == nil {
		return os.Stdout
	}
	return a.Stdout
}

func (a *App) revision() func(context.Context, []string) *int {
	if a.Revision == nil {
		return a.notmuchRevision
	}
	return a.Revision
}

func (a *App) notmuchRevision(ctx context.Context, env []string) *int {
	client := &notmuch.Client{Binary: "notmuch", Env: env, Timeout: 60 * time.Second}
	rev, err := client.Revision(ctx)
	if err != nil {
		return nil
	}
	value := rev.Revision
	return &value
}
