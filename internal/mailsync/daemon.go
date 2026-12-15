package mailsync

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/satchlj/mail/internal/config"
	"github.com/satchlj/mail/internal/imapidle"
	"github.com/satchlj/mail/internal/syncstate"
)

// Daemon defaults. They are fields on Daemon so tests can drive the whole
// schedule without waiting on real time.
const (
	// daemonDebounce collapses a burst of push notifications for one account
	// into a single pass. Servers commonly announce one delivery as several
	// untagged responses.
	daemonDebounce = 2 * time.Second
	// daemonBusyRetry and daemonBusyLimit describe what happens when an
	// API-spawned one-shot already holds sync.lock: the work is not dropped, it
	// waits for the other runner rather than racing it.
	daemonBusyRetry = 2 * time.Second
	daemonBusyLimit = 90 * time.Second
)

// Watcher is one account's push channel. Watch blocks until ctx is done and
// signals trigger, which is buffered: a signal that cannot be delivered means a
// pass is already queued for that account.
type Watcher interface {
	Name() string
	Watch(ctx context.Context, trigger chan<- struct{})
}

// Daemon is the long-lived scheduler. It replaces launchd's StartInterval with
// a ticker plus IMAP IDLE, and it schedules exactly the same unit of work the
// one-shot command runs, so a pass is identical however it was provoked.
//
// Only one pass runs at a time inside the daemon, and a pass still takes
// sync.lock, so a pass never races an API-spawned one-shot either.
type Daemon struct {
	App    *App
	Config *config.Config
	Stderr io.Writer

	// Interval overrides the configured full-pass interval.
	Interval time.Duration
	// Watchers replaces the IMAP IDLE watchers built from the config.
	Watchers []Watcher
	// Tick replaces the interval ticker.
	Tick <-chan time.Time
	// After and Now are the daemon's clock.
	After func(time.Duration) <-chan time.Time
	Now   func() time.Time

	Debounce    time.Duration
	BusyRetry   time.Duration
	BusyLimit   time.Duration
	logMutex    sync.Mutex
	workMutex   sync.Mutex
	workAll     bool
	workNames   map[string]bool
	workReadyAt time.Time
}

// RunDaemon runs the production daemon until ctx is cancelled.
func (a *App) RunDaemon(ctx context.Context, cfg *config.Config, stderr io.Writer) int {
	daemon := &Daemon{App: a, Config: cfg, Stderr: stderr}
	return daemon.Run(ctx)
}

// Run schedules passes until ctx is done, then returns ExitOK. Neither a failed
// pass nor a panicking one ends the loop: launchd's KeepAlive is the outer
// safety net, not the thing that keeps mail flowing.
func (d *Daemon) Run(ctx context.Context) int {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	watchers := d.watchers()
	var group sync.WaitGroup
	wake := make(chan struct{}, 1)
	names := make([]string, 0, len(watchers))
	for _, watcher := range watchers {
		trigger := make(chan struct{}, 1)
		names = append(names, watcher.Name())
		group.Add(2)
		go func(watcher Watcher) {
			defer group.Done()
			watcher.Watch(ctx, trigger)
		}(watcher)
		// The fan-in keeps each watcher's channel private, so one account's
		// signal can never be dropped because another account filled a shared one.
		go func(name string) {
			defer group.Done()
			for {
				select {
				case <-ctx.Done():
					return
				case <-trigger:
					d.mark(name)
					select {
					case wake <- struct{}{}:
					default:
					}
				}
			}
		}(watcher.Name())
	}

	interval := d.interval()
	idle := "none"
	if len(names) > 0 {
		sort.Strings(names)
		idle = strings.Join(names, ",")
	}
	d.log(fmt.Sprintf("daemon start interval=%s idle=%s", shortSeconds(interval), idle))

	tick := d.Tick
	if tick == nil {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		tick = ticker.C
	}

	// A pass at startup covers everything that changed while the daemon was down.
	d.pass(ctx, "all")

	for ctx.Err() == nil {
		target, wait, ok := d.take(d.now())
		if ok {
			d.pass(ctx, target)
			continue
		}
		var delayed <-chan time.Time
		if wait > 0 {
			// Work is queued but still inside its debounce window.
			delayed = d.after(wait)
		}
		select {
		case <-ctx.Done():
		case <-tick:
			d.markAll()
		case <-wake:
		case <-delayed:
		}
	}

	cancel()
	group.Wait()
	d.log("daemon stop")
	return ExitOK
}

// watchers builds one IMAP IDLE watcher per eligible account. An account whose
// credentials cannot be resolved is reported once and left to the ticker;
// nothing here is ever fatal, because a missing push hint only costs latency.
func (d *Daemon) watchers() []Watcher {
	if d.Watchers != nil {
		return d.Watchers
	}
	env := d.App.Environment(d.Config)
	var watchers []Watcher
	for _, account := range d.Config.Accounts {
		if !account.IdleWatched() {
			continue
		}
		watcher, err := imapidle.New(account, d.App.Home, env, d.log)
		if err != nil {
			d.log(account.Name + " idle unavailable: " + err.Error())
			continue
		}
		watchers = append(watchers, watcher)
	}
	return watchers
}

// pass runs one sync pass, waiting out a one-shot that holds sync.lock rather
// than dropping the work.
func (d *Daemon) pass(ctx context.Context, target string) {
	deadline := d.now().Add(d.busyLimit())
	for ctx.Err() == nil {
		code := d.runOnce(ctx, target)
		if code != ExitTempFail {
			if code != ExitOK && ctx.Err() == nil {
				d.log(fmt.Sprintf("daemon pass target=%s exit=%d", target, code))
			}
			return
		}
		if !d.now().Before(deadline) {
			// Another runner has held sync.lock for the whole window. The next
			// tick will try again; queuing more retries would only pile up.
			d.log(fmt.Sprintf("daemon busy target=%s gave-up after=%s", target, shortSeconds(d.busyLimit())))
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-d.after(d.busyRetry()):
		}
	}
}

// runOnce isolates one pass from the loop, so a panic inside a pass costs one
// pass rather than the scheduler.
func (d *Daemon) runOnce(ctx context.Context, target string) (code int) {
	defer func() {
		if recovered := recover(); recovered != nil {
			code = ExitFailed
			d.log(fmt.Sprintf("daemon pass target=%s panicked: %s", target, shortPanic(recovered)))
		}
	}()
	stderr := d.Stderr
	if stderr == nil {
		stderr = io.Discard
	}
	return d.App.RunOnce(ctx, d.Config, target, stderr)
}

// mark queues a pass for one account, starting its debounce window. A second
// trigger inside that window is absorbed rather than extending it, so a chatty
// server cannot postpone the pass indefinitely.
func (d *Daemon) mark(account string) {
	d.workMutex.Lock()
	defer d.workMutex.Unlock()
	if d.workNames == nil {
		d.workNames = map[string]bool{}
	}
	if len(d.workNames) == 0 {
		d.workReadyAt = d.now().Add(d.debounce())
	}
	d.workNames[account] = true
}

// markAll queues the periodic full pass, which runs without debouncing.
func (d *Daemon) markAll() {
	d.workMutex.Lock()
	defer d.workMutex.Unlock()
	d.workAll = true
}

// take claims the next pass. ok is false when there is nothing to do, in which
// case wait is how long until queued account work leaves its debounce window.
func (d *Daemon) take(now time.Time) (target string, wait time.Duration, ok bool) {
	d.workMutex.Lock()
	defer d.workMutex.Unlock()
	if d.workAll {
		// A full pass covers every account, so pending per-account work is
		// satisfied by it; anything signalled from here on re-queues itself.
		d.workAll = false
		d.workNames = nil
		return "all", 0, true
	}
	if len(d.workNames) == 0 {
		return "", 0, false
	}
	if now.Before(d.workReadyAt) {
		return "", d.workReadyAt.Sub(now), false
	}
	names := make([]string, 0, len(d.workNames))
	for name := range d.workNames {
		names = append(names, name)
	}
	sort.Strings(names)
	delete(d.workNames, names[0])
	if len(d.workNames) > 0 {
		// Whatever is left is already past its window.
		d.workReadyAt = now
	}
	return names[0], 0, true
}

func (d *Daemon) interval() time.Duration {
	if d.Interval > 0 {
		return d.Interval
	}
	seconds := d.Config.SyncIntervalSeconds
	if seconds < config.MinSyncIntervalSeconds {
		seconds = config.DefaultSyncIntervalSeconds
	}
	return time.Duration(seconds) * time.Second
}

func (d *Daemon) debounce() time.Duration {
	if d.Debounce > 0 {
		return d.Debounce
	}
	return daemonDebounce
}

func (d *Daemon) busyRetry() time.Duration {
	if d.BusyRetry > 0 {
		return d.BusyRetry
	}
	return daemonBusyRetry
}

func (d *Daemon) busyLimit() time.Duration {
	if d.BusyLimit > 0 {
		return d.BusyLimit
	}
	return daemonBusyLimit
}

func (d *Daemon) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

func (d *Daemon) after(delay time.Duration) <-chan time.Time {
	if d.After != nil {
		return d.After(delay)
	}
	return time.After(delay)
}

// log appends one line to sync.log. Watchers log from their own goroutines, so
// the append is serialized here rather than relying on O_APPEND alone.
func (d *Daemon) log(line string) {
	d.logMutex.Lock()
	defer d.logMutex.Unlock()
	if err := syncstate.AppendLog(d.Config.StateDir, line, d.now()); err != nil && d.Stderr != nil {
		fmt.Fprintln(d.Stderr, err)
	}
}

// shortSeconds renders a duration the way the log lines do: 120s, not 2m0s.
func shortSeconds(d time.Duration) string {
	return fmt.Sprintf("%ds", int64(d.Round(time.Second)/time.Second))
}

// shortPanic renders a recovered value as one bounded, single-line clause.
func shortPanic(recovered any) string {
	text := strings.Join(strings.Fields(fmt.Sprint(recovered)), " ")
	if len(text) > 120 {
		text = text[:120]
	}
	return text
}
