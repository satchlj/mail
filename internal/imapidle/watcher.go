package imapidle

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/satchlj/mail/internal/config"
)

// Defaults for a watcher's timers. They are fields rather than constants so
// tests can compress a 25-minute cycle into milliseconds.
const (
	// DefaultIdleRefresh is under the 29 minutes RFC 2177 allows an IDLE to sit
	// before the server may drop it.
	DefaultIdleRefresh = 25 * time.Minute
	// DefaultReadSlack is how long past a refresh a silent socket is tolerated
	// before it is treated as dead.
	DefaultReadSlack = 2 * time.Minute
	// DefaultCommandTimeout bounds every non-IDLE exchange.
	DefaultCommandTimeout = 2 * time.Minute
	// DefaultBackoffBase and DefaultBackoffCap bound reconnect attempts.
	DefaultBackoffBase = time.Second
	DefaultBackoffCap  = 5 * time.Minute
	// DefaultStableAfter is how long a session must last to count as healthy,
	// so a server that accepts and immediately drops us still backs off.
	DefaultStableAfter = time.Minute
)

// ErrNoIdle reports a server that cannot be watched. It is permanent: the
// watcher stops and the caller's periodic pass is the only sync trigger.
var ErrNoIdle = errors.New("server does not advertise IDLE")

// Unavailable reports a configuration the watcher cannot use at all. The caller
// logs it once and relies on the ticker.
type Unavailable struct{ Reason string }

func (e Unavailable) Error() string { return e.Reason }

// Watcher keeps one account's IMAP IDLE connection open and signals a channel
// whenever the server says the mailbox changed. It owns no mailbox state: the
// connection is read-only and the signal carries no message identity, only
// "something happened, sync this account".
type Watcher struct {
	Account     string
	Inbox       string
	Credentials Credentials
	// Env is the environment PassCmd runs under, matching the sync child
	// environment so the keychain behaves the same as it does for mbsync.
	Env []string
	// Dial defaults to implicit TLS against Credentials.Address().
	Dial Dialer
	// Log receives terse lifecycle lines. It must never be given mail
	// identifiers, user names, or anything derived from a password.
	Log func(string)

	Now    func() time.Time
	After  func(time.Duration) <-chan time.Time
	Jitter func() float64

	IdleRefresh    time.Duration
	ReadSlack      time.Duration
	CommandTimeout time.Duration
	BackoffBase    time.Duration
	BackoffCap     time.Duration
	StableAfter    time.Duration
}

// New builds a watcher for one mbsync account from its mbsync rc file. The
// credentials deliberately do not come from unified-mail's own config: mbsync
// already owns them, and a second copy would be a second thing to rotate.
func New(account *config.Account, home string, env []string, log func(string)) (*Watcher, error) {
	if !account.IdleWatched() {
		return nil, Unavailable{Reason: "idle disabled"}
	}
	credentials, err := LoadCredentials(account.MBSyncConfig, home, account.Channel)
	if err != nil {
		return nil, Unavailable{Reason: err.Error()}
	}
	if credentials.TLSType != TLSIMAPS {
		// STARTTLS and None are not implemented on purpose: this client would
		// have to get the upgrade exactly right to avoid sending a password in
		// the clear, and falling back to the ticker is free.
		return nil, Unavailable{Reason: "TLSType " + string(credentials.TLSType) + " is not implicit TLS"}
	}
	if credentials.User == "" {
		return nil, Unavailable{Reason: "no User configured"}
	}
	if credentials.PassCmd == "" && credentials.Pass == "" {
		return nil, Unavailable{Reason: "no PassCmd or Pass configured"}
	}
	inbox := account.Folders["inbox"]
	if inbox == "" {
		inbox = "INBOX"
	}
	return &Watcher{
		Account: account.Name, Inbox: inbox, Credentials: credentials,
		Env: env, Log: log,
	}, nil
}

// Name identifies the account this watcher triggers passes for.
func (w *Watcher) Name() string { return w.Account }

// Watch holds the connection open until ctx is done, sending on trigger
// whenever the mailbox changes. It returns only on shutdown or on a permanent
// failure, and never panics out into the daemon's worker.
func (w *Watcher) Watch(ctx context.Context, trigger chan<- struct{}) {
	attempt := 0
	for ctx.Err() == nil {
		started := w.now()
		err := w.session(ctx, trigger)
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, ErrNoIdle) {
			w.log(w.Account + " idle unavailable: server does not advertise IDLE")
			return
		}
		var authErr AuthError
		switch {
		case errors.As(err, &authErr):
			// A rejected password will be rejected again. Back off at the cap
			// immediately so a stale keychain entry cannot hammer the server into
			// locking the account.
			attempt = maxAttempt
		case w.now().Sub(started) >= w.duration(w.StableAfter, DefaultStableAfter):
			// The session did real work before failing, so this is not a server
			// refusing us; start over at the base delay.
			attempt = 0
		}
		delay := w.backoff(attempt)
		if attempt < maxAttempt {
			attempt++
		}
		w.log(fmt.Sprintf("%s idle disconnected: %s retry=%s",
			w.Account, shortReason(err), shortDuration(delay)))
		select {
		case <-ctx.Done():
			return
		case <-w.after(delay):
		}
	}
}

// session runs one connection from dial to disconnect.
func (w *Watcher) session(ctx context.Context, trigger chan<- struct{}) error {
	dial := w.Dial
	if dial == nil {
		dial = TLSDialer(nil)
	}
	conn, err := dial(ctx, w.Credentials.Address())
	if err != nil {
		return err
	}
	defer conn.Close()
	client := newClient(conn)
	command := w.duration(w.CommandTimeout, DefaultCommandTimeout)

	// Closing the socket on shutdown cannot be undone by the IDLE loop setting
	// its next deadline. An expired deadline alone can be overwritten there.
	shutdown := newPoker(conn, nil, ctx.Done(), causeShutdown)
	defer shutdown.close()

	_ = conn.SetDeadline(time.Now().Add(command))
	if err := client.readGreeting(); err != nil {
		return err
	}
	password, err := w.Credentials.Password(ctx, w.Env)
	if err != nil {
		return err
	}
	_ = conn.SetDeadline(time.Now().Add(command))
	if err := client.authenticate(w.Credentials.User, password); err != nil {
		return err
	}
	idle, err := client.hasCapability("IDLE")
	if err != nil {
		return err
	}
	if !idle {
		return ErrNoIdle
	}
	if err := client.examine(w.Inbox); err != nil {
		return err
	}
	w.log(w.Account + " idle connected")
	// Mail can have arrived while this account was disconnected, and nothing
	// will announce it, so every successful connect is itself a trigger.
	w.fire(trigger)

	for {
		if err := w.idleRound(ctx, client, conn, trigger); err != nil {
			return err
		}
	}
}

// idleRound issues one IDLE and returns when it is time to issue the next one.
func (w *Watcher) idleRound(ctx context.Context, client *client, conn net.Conn, trigger chan<- struct{}) error {
	command := w.duration(w.CommandTimeout, DefaultCommandTimeout)
	refresh := w.duration(w.IdleRefresh, DefaultIdleRefresh)
	slack := w.duration(w.ReadSlack, DefaultReadSlack)

	tag := client.nextTag()
	_ = conn.SetDeadline(time.Now().Add(command))
	if err := client.write(tag + " IDLE\r\n"); err != nil {
		return err
	}
	// The server answers with a continuation once it is idling. Untagged data
	// may precede it and still matters.
	for {
		line, err := client.readLine()
		if err != nil {
			return err
		}
		if strings.HasPrefix(line, "+") {
			break
		}
		if isBye(line) {
			return errors.New("server sent BYE")
		}
		if interesting(line) {
			w.fire(trigger)
		}
		if strings.HasPrefix(line, tag+" ") {
			return errors.New("server refused IDLE")
		}
	}

	// The deadline sits past the refresh so a connection that died without a FIN
	// is detected here; the poker is what ends a healthy round on schedule.
	_ = conn.SetDeadline(time.Now().Add(refresh + slack))
	poker := newPoker(conn, w.after(refresh), nil, causeRefresh)
	var loopErr error
	for {
		line, err := client.readLine()
		if err != nil {
			loopErr = err
			break
		}
		if isBye(line) {
			loopErr = errors.New("server sent BYE")
			break
		}
		if interesting(line) {
			w.fire(trigger)
		}
		if strings.HasPrefix(line, tag+" ") {
			// The server ended IDLE itself. Start a fresh one.
			poker.close()
			return nil
		}
	}
	cause := poker.close()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if cause != causeRefresh {
		// Either a real protocol failure or the read deadline expiring past the
		// refresh, which means the socket is dead.
		return loopErr
	}

	// Refresh: end this IDLE politely and let the caller start another.
	_ = conn.SetDeadline(time.Now().Add(command))
	if err := client.write("DONE\r\n"); err != nil {
		return err
	}
	return client.awaitTagged(tag, func(line string) {
		if interesting(line) {
			w.fire(trigger)
		}
	})
}

// fire signals the daemon without blocking. A full channel already means a
// pass is queued for this account, which is exactly the coalescing wanted, so
// the log line is written only for a signal that was actually delivered.
func (w *Watcher) fire(trigger chan<- struct{}) {
	select {
	case trigger <- struct{}{}:
		w.log(w.Account + " idle trigger")
	default:
	}
}

// poke causes reflect the reason a read was interrupted.
const (
	causeNone     = ""
	causeShutdown = "shutdown"
	causeRefresh  = "refresh"
)

// poker interrupts socket I/O when a channel fires. Refresh expires the
// deadline; shutdown closes the connection permanently. close reports whether
// it fired and joins the goroutine before the caller resets refresh deadlines.
type poker struct {
	stop chan struct{}
	done chan struct{}
	mu   sync.Mutex
	why  string
}

// newPoker watches a timer and a done channel; a nil channel simply never
// fires, which is how one implementation serves both the shutdown watchdog and
// the per-round refresh timer.
func newPoker(conn net.Conn, timer <-chan time.Time, done <-chan struct{}, cause string) *poker {
	p := &poker{stop: make(chan struct{}), done: make(chan struct{})}
	fired := func() {
		p.mu.Lock()
		p.why = cause
		p.mu.Unlock()
		if cause == causeShutdown {
			_ = conn.Close()
		} else {
			// Refresh must leave the connection usable for DONE and the next IDLE.
			_ = conn.SetDeadline(time.Now().Add(-time.Second))
		}
	}
	go func() {
		defer close(p.done)
		select {
		case <-timer:
			fired()
		case <-done:
			fired()
		case <-p.stop:
		}
	}()
	return p
}

func (p *poker) close() string {
	select {
	case <-p.stop:
	default:
		close(p.stop)
	}
	<-p.done
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.why
}

// maxAttempt is high enough that backoff saturates at the cap.
const maxAttempt = 30

func (w *Watcher) backoff(attempt int) time.Duration {
	base := w.duration(w.BackoffBase, DefaultBackoffBase)
	ceiling := w.duration(w.BackoffCap, DefaultBackoffCap)
	delay := base
	for i := 0; i < attempt && delay < ceiling; i++ {
		delay *= 2
	}
	if delay > ceiling || delay <= 0 {
		delay = ceiling
	}
	// Jitter over the lower half keeps several accounts on the same server from
	// reconnecting in lockstep after a restart.
	jitter := w.Jitter
	if jitter == nil {
		jitter = rand.Float64
	}
	return delay/2 + time.Duration(jitter()*float64(delay/2))
}

func (w *Watcher) duration(value, fallback time.Duration) time.Duration {
	if value > 0 {
		return value
	}
	return fallback
}

func (w *Watcher) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

func (w *Watcher) after(d time.Duration) <-chan time.Time {
	if w.After != nil {
		return w.After(d)
	}
	return time.After(d)
}

func (w *Watcher) log(line string) {
	if w.Log != nil {
		w.Log(line)
	}
}

// shortReason renders an error as one terse log-safe clause. Errors from this
// package never embed a password, and truncation keeps a hostile server from
// writing an arbitrarily long line into sync.log.
func shortReason(err error) string {
	if err == nil {
		return "closed"
	}
	reason := strings.Join(strings.Fields(err.Error()), " ")
	if reason == "" {
		return "closed"
	}
	if len(reason) > 80 {
		reason = reason[:80]
	}
	return reason
}

func shortDuration(d time.Duration) string {
	if d < time.Second {
		return d.Round(100 * time.Millisecond).String()
	}
	return d.Round(time.Second).String()
}
