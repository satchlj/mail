package mailsync

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/satchlj/mail/internal/config"
	"github.com/satchlj/mail/internal/flock"
	"github.com/satchlj/mail/internal/procrun"
)

// fakeWatcher stands in for an IMAP IDLE connection: the test decides when the
// account is announced as changed.
type fakeWatcher struct {
	account string
	fire    chan struct{}
	started chan struct{}
	once    sync.Once
}

func newFakeWatcher(account string) *fakeWatcher {
	return &fakeWatcher{account: account, fire: make(chan struct{}, 16), started: make(chan struct{})}
}

func (w *fakeWatcher) Name() string { return w.account }

func (w *fakeWatcher) Watch(ctx context.Context, trigger chan<- struct{}) {
	w.once.Do(func() { close(w.started) })
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.fire:
			// Same non-blocking send a real watcher uses: a full channel already
			// means a pass is queued.
			select {
			case trigger <- struct{}{}:
			default:
			}
		}
	}
}

// daemonHarness runs a daemon over the existing fake runner, with the interval
// ticker in the test's hand.
type daemonHarness struct {
	t       *testing.T
	daemon  *Daemon
	config  *config.Config
	runner  *fakeRunner
	tick    chan time.Time
	cancel  context.CancelFunc
	stopped chan struct{}
	exit    int

	mu    sync.Mutex
	waits []time.Duration
}

func newDaemonHarness(t *testing.T, tune func(*Daemon)) *daemonHarness {
	t.Helper()
	_, cfg := writeConfig(t)
	h := &daemonHarness{
		t: t, config: cfg, runner: &fakeRunner{},
		tick: make(chan time.Time, 1), stopped: make(chan struct{}),
	}
	app := &App{
		Home: "/home", Runner: h.runner, Notifier: NoopNotifier{}, Now: time.Now,
		LoadConfig: config.Load, Revision: func(context.Context, []string) *int { return nil },
	}
	h.daemon = &Daemon{
		App: app, Config: cfg, Stderr: io.Discard,
		Tick: h.tick, Watchers: []Watcher{},
		After: func(d time.Duration) <-chan time.Time {
			h.mu.Lock()
			h.waits = append(h.waits, d)
			h.mu.Unlock()
			return time.After(d)
		},
		Debounce: 40 * time.Millisecond,
	}
	if tune != nil {
		tune(h.daemon)
	}
	return h
}

func (h *daemonHarness) start() {
	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	go func() {
		defer close(h.stopped)
		h.exit = h.daemon.Run(ctx)
	}()
	h.t.Cleanup(h.stop)
}

func (h *daemonHarness) stop() {
	h.cancel()
	select {
	case <-h.stopped:
	case <-time.After(10 * time.Second):
		h.t.Fatal("daemon did not stop")
	}
}

// targets lists the account command of every run so far, which is the
// observable shape of the passes the daemon scheduled.
func (h *daemonHarness) targets() []string {
	h.runner.mu.Lock()
	defer h.runner.mu.Unlock()
	var out []string
	for _, call := range h.runner.calls {
		if base := filepath.Base(call.argv[0]); base != "notmuch" {
			out = append(out, base)
		}
	}
	return out
}

func (h *daemonHarness) awaitTargets(want int) []string {
	h.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if got := h.targets(); len(got) >= want {
			return got
		}
		time.Sleep(time.Millisecond)
	}
	h.t.Fatalf("only %v account runs, want %d", h.targets(), want)
	return nil
}

func (h *daemonHarness) syncLog() string {
	data, _ := os.ReadFile(filepath.Join(h.config.StateDir, "sync.log"))
	return string(data)
}

func (h *daemonHarness) awaitLog(substring string) {
	h.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(h.syncLog(), substring) {
			return
		}
		time.Sleep(time.Millisecond)
	}
	h.t.Fatalf("sync.log never contained %q:\n%s", substring, h.syncLog())
}

// settle gives the daemon a chance to schedule work it should not schedule.
func (h *daemonHarness) settle() { time.Sleep(150 * time.Millisecond) }

func TestDaemonRunsAStartupPassThenTicks(t *testing.T) {
	h := newDaemonHarness(t, nil)
	h.start()
	// The startup pass covers everything that changed while the daemon was down.
	if got := h.awaitTargets(2); got[0] != "gmi" || got[1] != "mbsync" {
		t.Fatalf("startup pass = %v", got)
	}
	h.awaitLog("daemon start interval=120s idle=none")
	h.tick <- time.Now()
	if got := h.awaitTargets(4); got[2] != "gmi" || got[3] != "mbsync" {
		t.Fatalf("tick pass = %v", got)
	}
	h.stop()
	h.awaitLog("daemon stop")
	if h.exit != ExitOK {
		t.Fatalf("exit = %d", h.exit)
	}
}

func TestDaemonTriggerRunsOnlyThatAccount(t *testing.T) {
	watcher := newFakeWatcher("migadu")
	h := newDaemonHarness(t, func(d *Daemon) { d.Watchers = []Watcher{watcher} })
	h.start()
	h.awaitTargets(2)
	h.awaitLog("daemon start interval=120s idle=migadu")
	<-watcher.started
	watcher.fire <- struct{}{}
	if got := h.awaitTargets(3); got[2] != "mbsync" {
		t.Fatalf("triggered pass = %v", got)
	}
	// A push for one account is one account's pass, not a full sweep.
	h.settle()
	if got := h.targets(); len(got) != 3 {
		t.Fatalf("trigger produced %v", got)
	}
}

func TestDaemonCoalescesABurstIntoOnePass(t *testing.T) {
	watcher := newFakeWatcher("migadu")
	h := newDaemonHarness(t, func(d *Daemon) { d.Watchers = []Watcher{watcher} })
	h.start()
	h.awaitTargets(2)
	<-watcher.started
	for i := 0; i < 8; i++ {
		watcher.fire <- struct{}{}
	}
	h.awaitTargets(3)
	h.settle()
	if got := h.targets(); len(got) != 3 {
		t.Fatalf("a burst inside the debounce window produced %v", got)
	}
}

func TestDaemonQueuesExactlyOneFollowUpForATriggerDuringAPass(t *testing.T) {
	watcher := newFakeWatcher("migadu")
	h := newDaemonHarness(t, func(d *Daemon) { d.Watchers = []Watcher{watcher} })
	var once sync.Once
	// observe runs inside the runner, which is inside the pass, so these
	// triggers arrive while a pass for this account is in flight.
	h.runner.observe = func(argv []string) {
		if filepath.Base(argv[0]) != "mbsync" {
			return
		}
		once.Do(func() {
			for i := 0; i < 4; i++ {
				watcher.fire <- struct{}{}
			}
		})
	}
	h.start()
	// The startup pass itself runs mbsync, so the triggers land during it.
	h.awaitTargets(3)
	h.settle()
	if got := h.targets(); len(got) != 3 {
		t.Fatalf("mid-pass triggers produced %v, want exactly one follow-up", got)
	}
	if got := h.targets(); got[2] != "mbsync" {
		t.Fatalf("follow-up pass = %v", got)
	}
}

func TestDaemonWaitsOutASyncLockHeldElsewhere(t *testing.T) {
	h := newDaemonHarness(t, func(d *Daemon) {
		d.BusyRetry = 5 * time.Millisecond
		d.BusyLimit = 5 * time.Second
	})
	// An API-spawned one-shot is mid-run when the daemon starts.
	lock, acquired, err := flock.TryExclusive(filepath.Join(h.config.StateDir, "sync.lock"))
	if err != nil || !acquired {
		t.Fatalf("lock acquired=%v err=%v", acquired, err)
	}
	h.start()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		h.mu.Lock()
		retries := len(h.waits)
		h.mu.Unlock()
		if retries >= 3 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if got := h.targets(); len(got) != 0 {
		t.Fatalf("daemon ran a pass while sync.lock was held: %v", got)
	}
	// Releasing the lock lets the queued work through without another tick.
	_ = lock.Close()
	h.awaitTargets(2)
}

func TestDaemonGivesUpOnAPermanentlyHeldLockAndKeepsScheduling(t *testing.T) {
	h := newDaemonHarness(t, func(d *Daemon) {
		d.BusyRetry = 2 * time.Millisecond
		d.BusyLimit = 30 * time.Millisecond
	})
	lock, acquired, err := flock.TryExclusive(filepath.Join(h.config.StateDir, "sync.lock"))
	if err != nil || !acquired {
		t.Fatalf("lock acquired=%v err=%v", acquired, err)
	}
	defer lock.Close()
	h.start()
	h.awaitLog("daemon busy target=all gave-up")
	// Giving up is per pass, not permanent: the next tick tries again.
	h.tick <- time.Now()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Count(h.syncLog(), "gave-up") >= 2 {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("the next tick did not retry:\n%s", h.syncLog())
}

func TestDaemonSurvivesAPanickingPass(t *testing.T) {
	h := newDaemonHarness(t, nil)
	var once sync.Once
	h.runner.onRun = func(int) {
		once.Do(func() { panic("notmuch exploded") })
	}
	h.start()
	h.awaitLog("daemon pass target=all panicked: notmuch exploded")
	// The scheduler is still alive and still running whole passes.
	h.tick <- time.Now()
	h.awaitTargets(2)
}

func TestDaemonLogsAFailedPassAndKeepsGoing(t *testing.T) {
	h := newDaemonHarness(t, nil)
	h.runner.results = []procrun.Result{{Code: 3}}
	h.start()
	h.awaitLog("daemon pass target=all exit=1")
	h.tick <- time.Now()
	h.awaitTargets(4)
}

func TestDaemonShutdownLeavesNoGoroutines(t *testing.T) {
	before := settledGoroutines(0)
	watchers := []Watcher{newFakeWatcher("migadu"), newFakeWatcher("gmail")}
	h := newDaemonHarness(t, func(d *Daemon) { d.Watchers = watchers })
	h.start()
	h.awaitTargets(2)
	for _, watcher := range watchers {
		<-watcher.(*fakeWatcher).started
	}
	h.stop()
	if after := settledGoroutines(before); after > before {
		t.Fatalf("goroutines %d -> %d after shutdown", before, after)
	}
	if !strings.Contains(h.syncLog(), "daemon stop") {
		t.Fatalf("no stop line:\n%s", h.syncLog())
	}
}

// settledGoroutines waits briefly for the count to fall back to target, so a
// goroutine that is already returning is not mistaken for a leak.
func settledGoroutines(target int) int {
	count := runtime.NumGoroutine()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && count > target {
		time.Sleep(10 * time.Millisecond)
		count = runtime.NumGoroutine()
	}
	return count
}

func TestDaemonIntervalComesFromConfigAndOverride(t *testing.T) {
	h := newDaemonHarness(t, nil)
	h.config.SyncIntervalSeconds = 300
	if got := h.daemon.interval(); got != 5*time.Minute {
		t.Fatalf("interval = %v", got)
	}
	h.daemon.Interval = 45 * time.Second
	if got := h.daemon.interval(); got != 45*time.Second {
		t.Fatalf("override = %v", got)
	}
}

func TestDaemonReportsUnwatchableAccountsOnce(t *testing.T) {
	_, cfg := writeConfig(t)
	// The fixture points at an mbsync config that does not exist, which is the
	// common shape of "this account cannot be watched".
	app := &App{Home: t.TempDir(), Runner: &fakeRunner{}, Notifier: NoopNotifier{},
		Now: time.Now, LoadConfig: config.Load, Revision: func(context.Context, []string) *int { return nil }}
	daemon := &Daemon{App: app, Config: cfg, Stderr: io.Discard}
	if watchers := daemon.watchers(); len(watchers) != 0 {
		t.Fatalf("watchers = %v", watchers)
	}
	data, err := os.ReadFile(filepath.Join(cfg.StateDir, "sync.log"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "migadu idle unavailable: read mbsync config") {
		t.Fatalf("sync.log = %s", data)
	}
	if strings.Contains(string(data), "gmail idle") {
		t.Fatalf("lieer account was considered for IDLE: %s", data)
	}
}

func TestRunDispatchesDaemonAndNamesItInUsage(t *testing.T) {
	path, _ := writeConfig(t)
	app := &App{Home: "/home", Runner: &fakeRunner{}, Notifier: NoopNotifier{}, Now: fixedClock(),
		LoadConfig: config.Load, Revision: func(context.Context, []string) *int { return nil }}
	var stderr strings.Builder
	if code := app.Run(context.Background(), []string{"--config", path, "nope"}, &stderr); code != ExitUsage {
		t.Fatalf("exit = %d", code)
	}
	if !strings.Contains(stderr.String(), "daemon") {
		t.Fatalf("usage line = %q", stderr.String())
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() { done <- app.Run(ctx, []string{"--config", path, DaemonCommand}, io.Discard) }()
	cancel()
	select {
	case code := <-done:
		if code != ExitOK {
			t.Fatalf("daemon exit = %d", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("daemon did not return after cancellation")
	}
}
