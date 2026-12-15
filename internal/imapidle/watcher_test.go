package imapidle

import (
	"context"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

// refreshMarker is the IdleRefresh value the tests use. It doubles as a key the
// fake clock recognizes, so a test can hold the re-IDLE timer open while every
// other wait (backoff, mostly) completes immediately.
const refreshMarker = 7 * time.Minute

// recorder collects log lines from every watcher goroutine.
type recorder struct {
	mu    sync.Mutex
	lines []string
}

func (r *recorder) log(line string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lines = append(r.lines, line)
}

func (r *recorder) text() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.lines, "\n")
}

// await polls the log until it contains substring.
func (r *recorder) await(t *testing.T, substring string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(r.text(), substring) {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("log never contained %q:\n%s", substring, r.text())
}

// clock is the watcher's injected timer. Every wait completes immediately
// except the re-IDLE refresh, which the test controls explicitly.
type clock struct {
	mu      sync.Mutex
	delays  []time.Duration
	blocked map[time.Duration]bool
	refresh chan time.Time
}

func newClock() *clock {
	return &clock{blocked: map[time.Duration]bool{refreshMarker: true}, refresh: make(chan time.Time, 1)}
}

func (c *clock) After(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	c.delays = append(c.delays, d)
	blocked := c.blocked[d]
	c.mu.Unlock()
	if blocked {
		return c.refresh
	}
	fired := make(chan time.Time, 1)
	fired <- time.Now()
	return fired
}

// backoffs returns every recorded wait that was not the refresh timer.
func (c *clock) backoffs() []time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []time.Duration
	for _, delay := range c.delays {
		if delay != refreshMarker {
			out = append(out, delay)
		}
	}
	return out
}

func (c *clock) awaitBackoffs(t *testing.T, want int) []time.Duration {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if delays := c.backoffs(); len(delays) >= want {
			return delays
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("only %v backoffs, want %d", c.backoffs(), want)
	return nil
}

type harness struct {
	watcher *Watcher
	trigger chan struct{}
	logs    *recorder
	clock   *clock
	cancel  context.CancelFunc
	stopped chan struct{}
}

// start runs a watcher against server until the test ends. tune runs before the
// watcher goroutine, so a test can retime it and teach the clock which waits to
// hold open.
func start(t *testing.T, server *fakeServer, tune func(*Watcher, *clock)) *harness {
	t.Helper()
	logs := &recorder{}
	timers := newClock()
	watcher := &Watcher{
		Account: "migadu",
		Inbox:   "INBOX",
		Credentials: Credentials{
			Host: "localhost", Port: 993, User: "person@example.test",
			Pass: "s3cr3t-not-in-logs", TLSType: TLSIMAPS,
		},
		Dial:           server.dialer,
		Log:            logs.log,
		After:          timers.After,
		Jitter:         func() float64 { return 1 },
		IdleRefresh:    refreshMarker,
		ReadSlack:      30 * time.Second,
		CommandTimeout: 5 * time.Second,
		BackoffBase:    time.Second,
		BackoffCap:     8 * time.Second,
	}
	if tune != nil {
		tune(watcher, timers)
	}
	ctx, cancel := context.WithCancel(context.Background())
	h := &harness{watcher: watcher, trigger: make(chan struct{}, 1), logs: logs, clock: timers,
		cancel: cancel, stopped: make(chan struct{})}
	go func() {
		defer close(h.stopped)
		watcher.Watch(ctx, h.trigger)
	}()
	t.Cleanup(h.stop)
	return h
}

func (h *harness) stop() {
	h.cancel()
	select {
	case <-h.stopped:
	case <-time.After(10 * time.Second):
		panic("watcher did not stop")
	}
}

func (h *harness) awaitTrigger(t *testing.T, why string) {
	t.Helper()
	select {
	case <-h.trigger:
	case <-time.After(5 * time.Second):
		t.Fatalf("no trigger for %s:\n%s", why, h.logs.text())
	}
}

func TestTriggersOnConnectAndOnMailboxChange(t *testing.T) {
	proceed := make(chan struct{})
	server := newFakeServer(t, func(s *fakeSession) {
		user, password := s.accept("IDLE")
		if user != "person@example.test" || password != "s3cr3t-not-in-logs" {
			t.Errorf("credentials = %q / (password mismatch: %v)", user, password != "s3cr3t-not-in-logs")
		}
		s.idle()
		<-proceed
		s.send("* 5 EXISTS")
		<-s.done()
	})
	h := start(t, server, nil)
	// Mail can arrive while disconnected, so connecting is itself a trigger.
	h.awaitTrigger(t, "connect")
	h.logs.await(t, "migadu idle connected")
	close(proceed)
	h.awaitTrigger(t, "EXISTS")
	if !strings.Contains(h.logs.text(), "migadu idle trigger") {
		t.Fatalf("no trigger line logged:\n%s", h.logs.text())
	}
}

func TestHostileUntaggedDataKeepsTheSessionAlive(t *testing.T) {
	proceed := make(chan struct{})
	resume := make(chan struct{})
	server := newFakeServer(t, func(s *fakeSession) {
		s.accept("IDLE")
		s.idle()
		<-proceed
		// The shapes that have made stock isync abort, plus outright garbage.
		s.send("* 12 FETCH (UID 91 MODSEQ (5432) FLAGS (\\Seen))")
		<-resume
		s.send("%s", "* OK [HIGHESTMODSEQ 5433] "+strings.Repeat("x", 400000))
		s.send("* SEARCH")
		s.send("garbage without a leading star")
		s.send("* 1 FETCH (BODY[HEADER] {12}")
		s.sendRaw("Subject: hi\n")
		s.send(")")
		s.send("* NO something went wrong but not fatally")
		s.send("* 6 EXISTS")
		<-s.done()
	})
	h := start(t, server, nil)
	h.awaitTrigger(t, "connect")
	close(proceed)
	h.awaitTrigger(t, "FETCH with MODSEQ")
	close(resume)
	h.awaitTrigger(t, "EXISTS after hostile data")
	if strings.Contains(h.logs.text(), "disconnected") {
		t.Fatalf("hostile data ended the session:\n%s", h.logs.text())
	}
}

func TestByeAndAbruptCloseReconnectWithGrowingBackoff(t *testing.T) {
	server := newFakeServer(t, func(s *fakeSession) {
		switch s.index {
		case 1:
			s.accept("IDLE")
			s.idle()
			s.send("* BYE server going down")
		case 2:
			s.accept("IDLE")
			s.idle()
			// Abrupt close with no BYE at all.
		default:
			s.accept("IDLE")
			s.idle()
			<-s.done()
		}
	})
	h := start(t, server, nil)
	if !server.waitSessions(3) {
		t.Fatalf("reconnects stalled at %d sessions:\n%s", server.Sessions(), h.logs.text())
	}
	h.logs.await(t, "idle disconnected: server sent BYE retry=1s")
	delays := h.clock.awaitBackoffs(t, 2)
	// Jitter is pinned to 1, so each delay is the full doubling step.
	if delays[0] != time.Second || delays[1] != 2*time.Second {
		t.Fatalf("backoff = %v, want [1s 2s]", delays)
	}
}

func TestRefreshSendsDoneAndStartsANewIdle(t *testing.T) {
	saw := make(chan string, 4)
	server := newFakeServer(t, func(s *fakeSession) {
		s.accept("IDLE")
		tag := s.idle()
		saw <- "idle"
		if line := s.readLine(); line != "DONE" {
			t.Errorf("expected DONE, got %q", line)
		}
		saw <- "done"
		s.send("%s OK idle terminated", tag)
		s.idle()
		saw <- "idle"
		<-s.done()
	})
	h := start(t, server, nil)
	h.awaitTrigger(t, "connect")
	if got := <-saw; got != "idle" {
		t.Fatalf("first command = %q", got)
	}
	// Fire the re-IDLE timer the fake clock has been holding open.
	h.clock.refresh <- time.Now()
	if got := <-saw; got != "done" {
		t.Fatalf("second event = %q", got)
	}
	if got := <-saw; got != "idle" {
		t.Fatalf("third event = %q", got)
	}
}

func TestAuthFailureBacksOffAtTheCapAndNeverLogsThePassword(t *testing.T) {
	const password = "correct-horse-battery-staple"
	server := newFakeServer(t, func(s *fakeSession) {
		s.greet("IDLE")
		s.authenticate(false)
	})
	h := start(t, server, func(w *Watcher, _ *clock) {
		w.Credentials.Pass = ""
		// The command is what production uses; it is run, but its output must
		// never reach a log line or an error string.
		w.Credentials.PassCmd = "printf '%s\\n'  " + password
		w.Env = []string{"PATH=/usr/bin:/bin"}
	})
	h.logs.await(t, "idle disconnected: authentication refused: NO")
	delays := h.clock.awaitBackoffs(t, 1)
	if delays[0] != h.watcher.BackoffCap {
		t.Fatalf("auth backoff = %v, want the cap %v", delays[0], h.watcher.BackoffCap)
	}
	if strings.Contains(h.logs.text(), password) {
		t.Fatalf("password appeared in logs:\n%s", h.logs.text())
	}
	if strings.Contains(h.logs.text(), "AUTHENTICATIONFAILED") {
		t.Fatalf("server detail was echoed into logs:\n%s", h.logs.text())
	}
}

func TestMissingIdleCapabilityStopsTheWatcher(t *testing.T) {
	server := newFakeServer(t, func(s *fakeSession) {
		// No capabilities in the greeting, so the client has to ask.
		s.greet("")
		s.authenticate(true)
		tag, rest := s.command()
		if !strings.EqualFold(rest, "CAPABILITY") {
			t.Errorf("expected CAPABILITY, got %q", rest)
		}
		s.send("* CAPABILITY IMAP4rev1 LITERAL+ MOVE")
		s.send("%s OK done", tag)
		<-s.done()
	})
	h := start(t, server, nil)
	h.logs.await(t, "migadu idle unavailable: server does not advertise IDLE")
	select {
	case <-h.stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("watcher kept running without IDLE")
	}
	if server.Sessions() != 1 {
		t.Fatalf("watcher reconnected %d times", server.Sessions())
	}
}

func TestReadDeadlineExpiryReconnects(t *testing.T) {
	server := newFakeServer(t, func(s *fakeSession) {
		s.accept("IDLE")
		s.idle()
		// Silence forever: only the read deadline can notice this connection.
		<-s.done()
	})
	h := start(t, server, func(w *Watcher, c *clock) {
		// Both timers are short, but the refresh timer is held open, so only the
		// read deadline can end this round.
		w.IdleRefresh = 50 * time.Millisecond
		w.ReadSlack = 100 * time.Millisecond
		c.blocked[w.IdleRefresh] = true
	})
	h.awaitTrigger(t, "connect")
	if !server.waitSessions(2) {
		t.Fatalf("dead connection was never detected:\n%s", h.logs.text())
	}
	if !strings.Contains(h.logs.text(), "idle disconnected: i/o timeout") &&
		!strings.Contains(h.logs.text(), "timeout") {
		t.Fatalf("expected a timeout disconnect:\n%s", h.logs.text())
	}
}

func TestCancelStopsTheWatcherPromptly(t *testing.T) {
	server := newFakeServer(t, func(s *fakeSession) {
		s.accept("IDLE")
		s.idle()
		<-s.done()
	})
	h := start(t, server, nil)
	h.awaitTrigger(t, "connect")
	h.cancel()
	select {
	case <-h.stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("cancel did not stop the watcher")
	}
	if strings.Contains(h.logs.text(), "idle disconnected") {
		t.Fatalf("shutdown was logged as a disconnect:\n%s", h.logs.text())
	}
}

// cancelDeadlineConn forces shutdown to interrupt the socket just before the
// IDLE loop installs its long read deadline. Both Close and an expired deadline
// count as an interrupt, so this also exercises the old deadline-only shutdown.
type cancelDeadlineConn struct {
	net.Conn
	cancel context.CancelFunc
	woke   chan struct{}
	once   sync.Once
}

func (c *cancelDeadlineConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(func() { close(c.woke) })
	return err
}

func (c *cancelDeadlineConn) SetDeadline(deadline time.Time) error {
	if time.Until(deadline) > time.Minute {
		c.cancel()
		<-c.woke
	}
	err := c.Conn.SetDeadline(deadline)
	if deadline.Before(time.Now()) {
		c.once.Do(func() { close(c.woke) })
	}
	return err
}

func TestCancelCannotBeOverwrittenByIdleDeadline(t *testing.T) {
	ready := make(chan *harness, 1)
	connection := make(chan net.Conn, 1)
	server := newFakeServer(t, func(s *fakeSession) {
		s.accept("IDLE")
		s.idle()
		<-s.done()
	})
	h := start(t, server, func(w *Watcher, _ *clock) {
		dial := w.Dial
		w.Dial = func(ctx context.Context, address string) (net.Conn, error) {
			conn, err := dial(ctx, address)
			if err != nil {
				return nil, err
			}
			wrapped := &cancelDeadlineConn{Conn: conn, woke: make(chan struct{}),
				cancel: func() { (<-ready).cancel() }}
			connection <- wrapped
			return wrapped, nil
		}
	})
	ready <- h
	select {
	case <-h.stopped:
	case <-time.After(5 * time.Second):
		// Unblock the old implementation so failure does not wedge cleanup.
		select {
		case conn := <-connection:
			_ = conn.Close()
		default:
		}
		t.Fatal("IDLE deadline overwrote the shutdown interrupt")
	}
}

func TestBackoffSaturatesAndJitterStaysInRange(t *testing.T) {
	watcher := &Watcher{BackoffBase: time.Second, BackoffCap: 10 * time.Second, Jitter: func() float64 { return 0 }}
	if got := watcher.backoff(0); got != 500*time.Millisecond {
		t.Fatalf("minimum jitter = %v", got)
	}
	watcher.Jitter = func() float64 { return 1 }
	for attempt, want := range map[int]time.Duration{0: time.Second, 1: 2 * time.Second, 5: 10 * time.Second, maxAttempt: 10 * time.Second} {
		if got := watcher.backoff(attempt); got != want {
			t.Fatalf("backoff(%d) = %v, want %v", attempt, got, want)
		}
	}
}
