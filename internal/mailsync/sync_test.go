package mailsync

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/satchlj/mail/internal/config"
	"github.com/satchlj/mail/internal/flock"
	"github.com/satchlj/mail/internal/procrun"
)

type runCall struct {
	argv []string
	cwd  string
	env  []string
}

type fakeRunner struct {
	mu      sync.Mutex
	results []procrun.Result
	calls   []runCall
	onRun   func(int)
	observe func([]string)
}

func (r *fakeRunner) Run(_ context.Context, argv []string, cwd string, env []string, output io.Writer) procrun.Result {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, runCall{append([]string(nil), argv...), cwd, append([]string(nil), env...)})
	if r.observe != nil {
		r.observe(argv)
	}
	if r.onRun != nil {
		r.onRun(len(r.calls))
	}
	if output != nil {
		fmt.Fprintf(output, "ran %s\n", strings.Join(argv, " "))
	}
	result := procrun.Result{}
	if len(r.results) > 0 {
		result, r.results = r.results[0], r.results[1:]
	}
	return result
}

type checkingNotifier struct {
	t         *testing.T
	calls     int
	revisions []int
}

func (n *checkingNotifier) NotifyNewMessages(_ context.Context, cfg *config.Config, _ []string, revision, _ *int) error {
	n.t.Helper()
	n.calls++
	if revision != nil {
		n.revisions = append(n.revisions, *revision)
	}
	data, err := os.ReadFile(cfg.StatusFile())
	if err != nil {
		n.t.Fatalf("status was not written before notify: %v", err)
	}
	var status map[string]any
	if err := json.Unmarshal(data, &status); err != nil || len(status) < n.calls {
		n.t.Fatalf("status at notify %d = %s err=%v", n.calls, data, err)
	}
	logData, err := os.ReadFile(filepath.Join(cfg.StateDir, "sync.log"))
	if n.calls == 1 && err == nil && len(logData) != 0 {
		n.t.Fatalf("current outcome logged before first notify: %q", logData)
	}
	if n.calls == 2 && strings.Contains(string(logData), "migadu") {
		n.t.Fatalf("current outcome logged before second notify: %q", logData)
	}
	return fmt.Errorf("push failure is best effort")
}

func writeConfig(t *testing.T) (string, *config.Config) {
	t.Helper()
	dir := t.TempDir()
	mail := filepath.Join(dir, "mail")
	state := filepath.Join(dir, "state")
	if err := os.MkdirAll(filepath.Join(mail, "account.gmail"), 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config.json")
	data := fmt.Sprintf(`{"instance":"t","mail_root":%q,"notmuch_config":%q,"state_dir":%q,"port":1,"accounts":[{"name":"gmail","kind":"lieer","tag":"gmail","lieer_dir":"account.gmail"},{"name":"migadu","kind":"mbsync","tag":"migadu","channel":"channel","mbsync_config":%q,"folders":{"inbox":"INBOX"}}]}`,
		mail, filepath.Join(dir, "notmuch-config"), state, filepath.Join(dir, "mbsyncrc"))
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return path, cfg
}

func fixedClock() func() time.Time {
	base := time.Date(2026, 7, 25, 12, 0, 0, 0, time.Local)
	var call int
	return func() time.Time {
		value := base.Add(time.Duration(call) * time.Second)
		call++
		return value
	}
}

func TestRunPreservesOrderIndexesFailuresAndNotifierTiming(t *testing.T) {
	path, cfg := writeConfig(t)
	runner := &fakeRunner{results: []procrun.Result{{Code: 7}, {Code: 0}, {Code: 0}, {Code: 0}}}
	notifier := &checkingNotifier{t: t}
	revision := 88
	app := &App{
		Home: "/test/home", BaseEnv: []string{"KEEP=yes", "PATH=old", "NOTMUCH_CONFIG=old"},
		Runner: runner, Notifier: notifier, Now: fixedClock(), LoadConfig: config.Load,
		Revision: func(context.Context, []string) *int { return &revision },
	}
	var stderr strings.Builder
	if code := app.Run(context.Background(), []string{"--config", path, "all"}, &stderr); code != ExitFailed {
		t.Fatalf("exit=%d stderr=%q", code, stderr.String())
	}
	wantArgv := [][]string{
		{"gmi", "sync"}, {"notmuch", "new"},
		{"mbsync", "-c", cfg.Accounts[1].MBSyncConfig, "channel"}, {"notmuch", "new"},
	}
	if len(runner.calls) != len(wantArgv) {
		t.Fatalf("calls = %#v", runner.calls)
	}
	for i := range wantArgv {
		if !reflect.DeepEqual(runner.calls[i].argv, wantArgv[i]) {
			t.Fatalf("call %d argv=%q want=%q", i, runner.calls[i].argv, wantArgv[i])
		}
	}
	if runner.calls[0].cwd != filepath.Join(cfg.MailRoot, "account.gmail") || runner.calls[2].cwd != "/test/home" {
		t.Fatalf("working directories = %q, %q", runner.calls[0].cwd, runner.calls[2].cwd)
	}
	if notifier.calls != 2 || !reflect.DeepEqual(notifier.revisions, []int{88, 88}) {
		t.Fatalf("notifier calls=%d revisions=%v", notifier.calls, notifier.revisions)
	}
	var status map[string]map[string]any
	data, _ := os.ReadFile(cfg.StatusFile())
	if err := json.Unmarshal(data, &status); err != nil {
		t.Fatal(err)
	}
	if status["gmail"]["last_exit"] != float64(7) || status["migadu"]["last_exit"] != float64(0) {
		t.Fatalf("status = %#v", status)
	}
	last, _ := os.ReadFile(filepath.Join(cfg.StateDir, "last-gmail.log"))
	if !strings.Contains(string(last), "ran gmi sync") || !strings.Contains(string(last), "ran notmuch new") {
		t.Fatalf("last log = %q", last)
	}
}

func TestCancellationStopsBeforeLaterAccountsAndPreservesTheirState(t *testing.T) {
	path, cfg := writeConfig(t)
	if err := os.MkdirAll(cfg.StateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	originalStatus := `{"migadu":{"last_attempt":11,"last_exit":0,"last_duration":2}}`
	if err := os.WriteFile(cfg.StatusFile(), []byte(originalStatus), 0o644); err != nil {
		t.Fatal(err)
	}
	laterLog := filepath.Join(cfg.StateDir, "last-migadu.log")
	if err := os.WriteFile(laterLog, []byte("keep me\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	runner := &fakeRunner{
		results: []procrun.Result{{Code: -1, Err: context.Canceled}, {Code: -1, Err: context.Canceled}},
		onRun: func(call int) {
			if call == 1 {
				cancel()
			}
		},
	}
	app := &App{Home: "/home", Runner: runner, Notifier: NoopNotifier{}, Now: fixedClock(), LoadConfig: config.Load,
		Revision: func(context.Context, []string) *int { return nil }}
	if code := app.Run(ctx, []string{"--config", path, "all"}, io.Discard); code != ExitFailed {
		t.Fatalf("exit = %d", code)
	}
	if len(runner.calls) != 2 || runner.calls[0].argv[0] != "gmi" || runner.calls[1].argv[0] != "notmuch" {
		t.Fatalf("calls = %#v", runner.calls)
	}
	data, err := os.ReadFile(cfg.StatusFile())
	if err != nil {
		t.Fatal(err)
	}
	var status map[string]map[string]any
	if err := json.Unmarshal(data, &status); err != nil {
		t.Fatal(err)
	}
	if status["migadu"]["last_attempt"] != float64(11) || status["gmail"]["last_exit"] != float64(-1) {
		t.Fatalf("status = %#v", status)
	}
	if data, err := os.ReadFile(laterLog); err != nil || string(data) != "keep me\n" {
		t.Fatalf("later log changed: %q err=%v", data, err)
	}
	syncLog, err := os.ReadFile(filepath.Join(cfg.StateDir, "sync.log"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(syncLog), "gmail canceled") || strings.Contains(string(syncLog), "gmail timeout") || strings.Contains(string(syncLog), "migadu") {
		t.Fatalf("cancellation log = %q", syncLog)
	}
}

func TestSyncLogUsesTimeoutOnlyForTimedOutResult(t *testing.T) {
	path, cfg := writeConfig(t)
	runner := &fakeRunner{results: []procrun.Result{{Code: -1, TimedOut: true, Err: context.DeadlineExceeded}, {Code: 0}}}
	app := &App{Home: "/home", Runner: runner, Notifier: NoopNotifier{}, Now: fixedClock(), LoadConfig: config.Load,
		Revision: func(context.Context, []string) *int { return nil }}
	if code := app.Run(context.Background(), []string{"--config", path, "gmail"}, io.Discard); code != ExitFailed {
		t.Fatalf("exit = %d", code)
	}
	data, err := os.ReadFile(filepath.Join(cfg.StateDir, "sync.log"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "gmail timeout") || strings.Contains(string(data), "gmail canceled") {
		t.Fatalf("timeout log = %q", data)
	}
}

func TestNotmuchFailureFailsSuccessAndSkipsNotifier(t *testing.T) {
	path, cfg := writeConfig(t)
	runner := &fakeRunner{results: []procrun.Result{{Code: 0}, {Code: 9}}}
	notifier := &checkingNotifier{t: t}
	app := &App{Home: "/home", Runner: runner, Notifier: notifier, Now: fixedClock(), LoadConfig: config.Load,
		Revision: func(context.Context, []string) *int { return nil }}
	if code := app.Run(context.Background(), []string{"--config", path, "gmail"}, io.Discard); code != ExitFailed {
		t.Fatalf("exit = %d", code)
	}
	if notifier.calls != 0 {
		t.Fatalf("notifier called %d times", notifier.calls)
	}
	data, _ := os.ReadFile(cfg.StatusFile())
	if !strings.Contains(string(data), `"last_exit": 9`) {
		t.Fatalf("status = %s", data)
	}
}

func TestBusyUsageAndUnknownAccountExitCodes(t *testing.T) {
	path, cfg := writeConfig(t)
	app := &App{Home: "/home", Runner: &fakeRunner{}, Now: fixedClock(), LoadConfig: config.Load,
		Revision: func(context.Context, []string) *int { return nil }}
	if code := app.Run(context.Background(), []string{"--config"}, io.Discard); code != ExitUsage {
		t.Fatalf("missing config exit = %d", code)
	}
	if code := app.Run(context.Background(), []string{"--config", path, "nope"}, io.Discard); code != ExitUsage {
		t.Fatalf("unknown account exit = %d", code)
	}
	lock, acquired, err := flock.TryExclusive(filepath.Join(cfg.StateDir, "sync.lock"))
	if err != nil || !acquired {
		t.Fatalf("lock acquired=%v err=%v", acquired, err)
	}
	defer lock.Close()
	if code := app.Run(context.Background(), []string{"--config", path}, io.Discard); code != ExitTempFail {
		t.Fatalf("busy exit = %d", code)
	}
	if code := app.Run(context.Background(), []string{"--config", path, DrainCommand}, io.Discard); code != ExitTempFail {
		t.Fatalf("busy drain exit = %d", code)
	}
}

// heldElsewhere reports whether another descriptor owns path. BSD advisory
// locks are per descriptor, so this sees the run's own lock too.
func heldElsewhere(t *testing.T, path string) bool {
	t.Helper()
	lock, acquired, err := flock.TryExclusive(path)
	if err != nil {
		t.Fatalf("probe %q: %v", path, err)
	}
	if acquired {
		_ = lock.Close()
	}
	return !acquired
}

func TestSharedLockCoversLocalWorkOnlyAndMovedAccountsJoinTheRun(t *testing.T) {
	path, cfg := writeConfig(t)
	mutationLock := filepath.Join(cfg.StateDir, "lock")
	runLock := filepath.Join(cfg.StateDir, "sync.lock")
	type observation struct {
		command string
		shared  bool
	}
	var seen []observation
	runner := &fakeRunner{results: []procrun.Result{{Code: 0}, {Code: 0}, {Code: 0}, {Code: 0}}}
	runner.observe = func(argv []string) {
		if !heldElsewhere(t, runLock) {
			t.Errorf("sync.lock was free during %q", argv)
		}
		seen = append(seen, observation{filepath.Base(argv[0]), heldElsewhere(t, mutationLock)})
	}
	moverSawLock := false
	app := &App{
		Home: "/home", Runner: runner, Notifier: NoopNotifier{}, Now: fixedClock(), LoadConfig: config.Load,
		Revision: func(context.Context, []string) *int { return nil },
		Mover: func(context.Context, *config.Config, []string) (map[string]bool, error) {
			moverSawLock = heldElsewhere(t, mutationLock) && heldElsewhere(t, runLock)
			return map[string]bool{"migadu": true}, nil
		},
	}
	// Only gmail is requested; migadu joins because the mover moved its files.
	if code := app.Run(context.Background(), []string{"--config", path, "gmail"}, io.Discard); code != ExitOK {
		t.Fatalf("exit = %d", code)
	}
	if !moverSawLock {
		t.Fatal("mover ran without both locks")
	}
	want := []observation{
		{"gmi", true}, {"notmuch", true},
		{"mbsync", false}, {"notmuch", true},
	}
	if !reflect.DeepEqual(seen, want) {
		t.Fatalf("lock state = %#v", seen)
	}
	if heldElsewhere(t, mutationLock) || heldElsewhere(t, runLock) {
		t.Fatal("a lock outlived the run")
	}
}

func TestDrainAppliesPendingIntentWithoutNetworkOrStatus(t *testing.T) {
	path, cfg := writeConfig(t)
	runner := &fakeRunner{}
	locked := false
	app := &App{
		Home: "/home", Runner: runner, Notifier: NoopNotifier{}, Now: fixedClock(), LoadConfig: config.Load,
		Revision: func(context.Context, []string) *int { t.Fatal("drain read the revision"); return nil },
		Mover: func(_ context.Context, moved *config.Config, _ []string) (map[string]bool, error) {
			locked = heldElsewhere(t, filepath.Join(moved.StateDir, "lock")) &&
				heldElsewhere(t, filepath.Join(moved.StateDir, "sync.lock"))
			return map[string]bool{"migadu": true}, nil
		},
	}
	if code := app.Run(context.Background(), []string{"--config", path, DrainCommand}, io.Discard); code != ExitOK {
		t.Fatalf("exit = %d", code)
	}
	if !locked {
		t.Fatal("drain ran the mover without both locks")
	}
	if len(runner.calls) != 0 {
		t.Fatalf("drain ran commands: %#v", runner.calls)
	}
	if _, err := os.Stat(cfg.StatusFile()); !os.IsNotExist(err) {
		t.Fatalf("drain wrote status: %v", err)
	}
}

func TestDrainReportsMoverFailure(t *testing.T) {
	path, _ := writeConfig(t)
	app := &App{
		Home: "/home", Runner: &fakeRunner{}, Notifier: NoopNotifier{}, Now: fixedClock(), LoadConfig: config.Load,
		Mover: func(context.Context, *config.Config, []string) (map[string]bool, error) {
			return nil, fmt.Errorf("pending intent unreadable")
		},
	}
	var stderr strings.Builder
	if code := app.Run(context.Background(), []string{"--config", path, DrainCommand}, &stderr); code != ExitFailed {
		t.Fatalf("exit = %d", code)
	}
	if !strings.Contains(stderr.String(), "pending intent unreadable") {
		t.Fatalf("stderr = %q", stderr.String())
	}
}

func TestRunIntegrationWithRealRunnerAndFakeExecutables(t *testing.T) {
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	bin := filepath.Join(home, ".local", "bin")
	mail := filepath.Join(dir, "mail", "account.gmail")
	state := filepath.Join(dir, "state")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(mail, 0o755); err != nil {
		t.Fatal(err)
	}
	gmi := "#!/bin/sh\nprintf 'gmi:%s:%s\\n' \"$1\" \"$NOTMUCH_CONFIG\"\n"
	notmuch := "#!/bin/sh\nif [ \"$1\" = count ]; then printf '0\\tuuid\\t5\\n'; else printf 'indexed\\n'; fi\n"
	if err := os.WriteFile(filepath.Join(bin, "gmi"), []byte(gmi), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "notmuch"), []byte(notmuch), 0o755); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, "config.json")
	notmuchConfig := filepath.Join(dir, "notmuch-config")
	data := fmt.Sprintf(`{"instance":"t","mail_root":%q,"notmuch_config":%q,"state_dir":%q,"port":1,"accounts":[{"name":"gmail","kind":"lieer","tag":"gmail","lieer_dir":"account.gmail"}]}`,
		filepath.Dir(mail), notmuchConfig, state)
	if err := os.WriteFile(configPath, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	app := &App{
		Home: home, BaseEnv: []string{"HOME=" + home},
		Runner:   procrun.Runner{Timeout: time.Second, Grace: 100 * time.Millisecond},
		Notifier: NoopNotifier{}, Now: fixedClock(), LoadConfig: config.Load,
	}
	app.Revision = app.notmuchRevision
	if code := app.Run(context.Background(), []string{"--config", configPath}, io.Discard); code != ExitOK {
		t.Fatalf("exit = %d", code)
	}
	last, err := os.ReadFile(filepath.Join(state, "last-gmail.log"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(last), "gmi:sync:"+notmuchConfig) || !strings.Contains(string(last), "indexed") {
		t.Fatalf("last log = %q", last)
	}
}

func TestBuildEnvironmentAndAccountCommand(t *testing.T) {
	_, cfg := writeConfig(t)
	env := BuildEnvironment([]string{"X=1", "PATH=/opt/venv/bin:/usr/bin", "NOTMUCH_CONFIG=bad"}, "/h", "/n")
	wantPath := "PATH=" + strings.Join([]string{"/h/.local/bin", "/usr/local/bin", "/opt/homebrew/bin", "/opt/venv/bin", "/usr/bin", "/bin"}, string(os.PathListSeparator))
	if !contains(env, wantPath) || !contains(env, "NOTMUCH_CONFIG=/n") || contains(env, "NOTMUCH_CONFIG=bad") {
		t.Fatalf("env = %q", env)
	}
	argv, cwd := AccountCommand("/h", cfg, cfg.Accounts[1])
	if argv[0] != "mbsync" || argv[1] != "-c" || cwd != "/h" {
		t.Fatalf("argv=%q cwd=%q", argv, cwd)
	}
}

func contains(values []string, target string) bool {
	for _, value := range values {
		if value == target {
			return true
		}
	}
	return false
}

func TestNewAppUsesProductionPushNotifier(t *testing.T) {
	app, err := NewApp()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := app.Notifier.(pushNotifier); !ok {
		t.Fatalf("production notifier = %T", app.Notifier)
	}
	if app.Mover == nil {
		t.Fatal("production app has no mover")
	}
	if app.Waker == nil {
		t.Fatal("production app does not wake snoozes")
	}
}

type revisionCaptureNotifier struct {
	before  *int
	current *int
}

func (n *revisionCaptureNotifier) NotifyNewMessages(_ context.Context, _ *config.Config, _ []string, before, current *int) error {
	n.before = before
	n.current = current
	return nil
}

func TestSuccessfulIndexProbesNewerRevisionForMissingPreSyncCursor(t *testing.T) {
	path, _ := writeConfig(t)
	runner := &fakeRunner{results: []procrun.Result{{Code: 0}, {Code: 0}}}
	notifier := &revisionCaptureNotifier{}
	calls := 0
	app := &App{
		Home: "/home", Runner: runner, Notifier: notifier, Now: fixedClock(), LoadConfig: config.Load,
		Revision: func(context.Context, []string) *int {
			calls++
			if calls == 1 {
				return nil
			}
			newer := 42
			return &newer
		},
	}
	if code := app.Run(context.Background(), []string{"--config", path, "gmail"}, io.Discard); code != ExitOK {
		t.Fatalf("exit = %d", code)
	}
	if calls != 2 || notifier.before != nil || notifier.current == nil || *notifier.current != 42 {
		t.Fatalf("revision calls=%d before=%v current=%v", calls, notifier.before, notifier.current)
	}
}
