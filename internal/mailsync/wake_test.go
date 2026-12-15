package mailsync

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/satchlj/mail/internal/config"
	"github.com/satchlj/mail/internal/maildirmove"
	"github.com/satchlj/mail/internal/notmuch"
	"github.com/satchlj/mail/internal/procrun"
	"github.com/satchlj/mail/internal/snooze"
)

// The waker runs under the mutation lock before the run's starting revision is
// read and before the mover, and an account it changed joins the run even when
// the pass was for another account.
func TestWakeRunsUnderTheLockBeforeTheRevisionAndItsAccountsJoinTheRun(t *testing.T) {
	path, cfg := writeConfig(t)
	mutationLock := filepath.Join(cfg.StateDir, "lock")
	runner := &fakeRunner{results: []procrun.Result{{Code: 0}, {Code: 0}, {Code: 0}, {Code: 0}}}
	clock := time.Date(2026, 10, 14, 9, 0, 0, 0, time.UTC)
	var order []string
	app := &App{
		Home: "/home", Runner: runner, Notifier: NoopNotifier{}, LoadConfig: config.Load,
		Now: func() time.Time { return clock },
		Revision: func(context.Context, []string) *int {
			order = append(order, "revision")
			return nil
		},
		Waker: func(_ context.Context, _ *config.Config, _ []string, now time.Time) (map[string]bool, error) {
			if !heldElsewhere(t, mutationLock) {
				t.Error("waker ran without the mutation lock")
			}
			if !now.Equal(clock) {
				t.Errorf("waker now = %v", now)
			}
			order = append(order, "wake")
			return map[string]bool{"migadu": true}, nil
		},
		Mover: func(context.Context, *config.Config, []string) (map[string]bool, error) {
			order = append(order, "move")
			return map[string]bool{}, nil
		},
	}
	if code := app.Run(context.Background(), []string{"--config", path, "gmail"}, io.Discard); code != ExitOK {
		t.Fatalf("exit = %d", code)
	}
	// The notifier's revisions come after these three, one pair per account.
	if !reflect.DeepEqual(order[:3], []string{"wake", "revision", "move"}) {
		t.Fatalf("order = %q", order)
	}
	var commands []string
	for _, call := range runner.calls {
		commands = append(commands, filepath.Base(call.argv[0]))
	}
	if !reflect.DeepEqual(commands, []string{"gmi", "notmuch", "mbsync", "notmuch"}) {
		t.Fatalf("woken account did not join the run: %q", commands)
	}
}

// A failed wake is reported like a failed move, without stopping the mover or
// the sync; what it changed before failing still joins the run.
func TestWakeFailureDoesNotStopTheMoverOrTheSync(t *testing.T) {
	path, _ := writeConfig(t)
	runner := &fakeRunner{}
	moverRan := false
	app := &App{
		Home: "/home", Runner: runner, Notifier: NoopNotifier{}, Now: fixedClock(), LoadConfig: config.Load,
		Revision: func(context.Context, []string) *int { return nil },
		Waker: func(context.Context, *config.Config, []string, time.Time) (map[string]bool, error) {
			return map[string]bool{"migadu": true}, errors.New("index is busy")
		},
		Mover: func(context.Context, *config.Config, []string) (map[string]bool, error) {
			moverRan = true
			return nil, nil
		},
	}
	var stderr strings.Builder
	if code := app.Run(context.Background(), []string{"--config", path, "gmail"}, &stderr); code != ExitFailed {
		t.Fatalf("exit = %d", code)
	}
	if !moverRan {
		t.Fatal("a wake failure stopped the mover")
	}
	if !strings.Contains(stderr.String(), "wake snoozed mail: index is busy") {
		t.Fatalf("stderr = %q", stderr.String())
	}
	if len(runner.calls) != 4 || filepath.Base(runner.calls[2].argv[0]) != "mbsync" {
		t.Fatalf("calls = %#v", runner.calls)
	}
}

// Drain exists to hand the store to another implementation and wakes nothing.
func TestDrainDoesNotWakeSnoozes(t *testing.T) {
	path, _ := writeConfig(t)
	app := &App{
		Home: "/home", Runner: &fakeRunner{}, Notifier: NoopNotifier{}, Now: fixedClock(), LoadConfig: config.Load,
		Waker: func(context.Context, *config.Config, []string, time.Time) (map[string]bool, error) {
			t.Error("drain woke snoozes")
			return nil, nil
		},
	}
	if code := app.Run(context.Background(), []string{"--config", path, DrainCommand}, io.Discard); code != ExitOK {
		t.Fatalf("exit = %d", code)
	}
}

// wakeStore is a disposable maildir indexed by the real notmuch binary: a
// Gmail account, an mbsync account with an Archive folder, and an mbsync
// account without one, which cannot unarchive.
type wakeStore struct {
	t   *testing.T
	cfg *config.Config
	nm  *notmuch.Client
}

func newWakeStore(t *testing.T) *wakeStore {
	t.Helper()
	if _, err := exec.LookPath("notmuch"); err != nil {
		t.Skip("notmuch is not installed")
	}
	dir := t.TempDir()
	mail := filepath.Join(dir, "mail")
	for _, folder := range []string{"account.gmail/mail", "account.work/INBOX", "account.work/Archive", "account.work/Trash", "account.bare/INBOX"} {
		for _, sub := range []string{"cur", "new", "tmp"} {
			if err := os.MkdirAll(filepath.Join(mail, folder, sub), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	notmuchConfig := filepath.Join(dir, "notmuch-config")
	if err := os.WriteFile(notmuchConfig, []byte(fmt.Sprintf(
		"[database]\npath=%s\n\n[new]\ntags=unread\n\n[search]\nexclude_tags=deleted;spam\n", mail)), 0o644); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, "config.json")
	if err := os.WriteFile(configPath, []byte(fmt.Sprintf(`{"instance":"t","mail_root":%q,"notmuch_config":%q,"state_dir":%q,"port":1,"accounts":[
		{"name":"gmail","kind":"lieer","tag":"gmail","lieer_dir":"account.gmail"},
		{"name":"work","kind":"mbsync","tag":"work","channel":"work","folders":{"inbox":"INBOX","archive":"Archive","trash":"Trash"}},
		{"name":"bare","kind":"mbsync","tag":"bare","channel":"bare","folders":{"inbox":"INBOX"}}]}`,
		mail, notmuchConfig, filepath.Join(dir, "state"))), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	store := &wakeStore{t: t, cfg: cfg, nm: notmuch.NewClient(cfg.NotmuchConfig, os.Environ())}
	if err := store.nm.New(context.Background()); err != nil {
		t.Fatal(err)
	}
	return store
}

// deliver writes and indexes one read message in folder, with tags.
func (s *wakeStore) deliver(folder, messageID string, tags ...string) {
	s.t.Helper()
	body := fmt.Sprintf("From: a@example.test\nTo: me@example.test\nSubject: %s\nMessage-ID: <%s>\nDate: Thu, 1 Jan 2026 00:00:00 +0000\n\nbody\n", messageID, messageID)
	if err := os.WriteFile(filepath.Join(s.cfg.MailRoot, folder, "cur", messageID+":2,S"), []byte(body), 0o644); err != nil {
		s.t.Fatal(err)
	}
	if err := s.nm.New(context.Background()); err != nil {
		s.t.Fatal(err)
	}
	if err := s.nm.Tag(context.Background(), []string{messageID}, tags, nil); err != nil {
		s.t.Fatal(err)
	}
}

func (s *wakeStore) count(query string) int {
	s.t.Helper()
	count, err := s.nm.Count(context.Background(), query)
	if err != nil {
		s.t.Fatalf("count %q: %v", query, err)
	}
	return count
}

func (s *wakeStore) wake(now int64) (map[string]bool, error) {
	return Wake(context.Background(), s.nm, s.cfg, time.Unix(now, 0))
}

func TestWakeUnarchivesDueSnoozesAndLeavesTheRest(t *testing.T) {
	s := newWakeStore(t)
	s.deliver("account.gmail/mail", "g-due@x", "gmail")
	s.deliver("account.gmail/mail", "g-trashed@x", "gmail", "trash")
	s.deliver("account.gmail/mail", "g-later@x", "gmail")
	s.deliver("account.work/Archive", "w-due@x", "work")
	s.deliver("account.work/Trash", "w-trashed@x", "work")
	entries := []snooze.Entry{
		{Thread: "t1", IDs: []string{"g-due@x", "g-trashed@x"}, Until: 100},
		{Thread: "t2", IDs: []string{"w-due@x", "w-trashed@x"}, Until: 99},
		{Thread: "t3", IDs: []string{"g-later@x"}, Until: 101},
	}
	if err := snooze.Save(s.cfg.SnoozeFile(), entries); err != nil {
		t.Fatal(err)
	}

	changed, err := s.wake(100)
	if err != nil {
		t.Fatal(err)
	}
	if !changed["gmail"] || !changed["work"] || changed["bare"] {
		t.Fatalf("changed = %v", changed)
	}
	if s.count(`id:"g-due@x" and tag:inbox`) != 1 {
		t.Fatal("due Gmail message is not back in the inbox")
	}
	if s.count(`id:"g-trashed@x" and tag:inbox`) != 0 || s.count(`id:"g-later@x" and tag:inbox`) != 0 {
		t.Fatal("woke a trashed or not-yet-due Gmail message")
	}
	if s.count(`id:"w-due@x" and tag:um-pending-inbox-work`) != 1 {
		t.Fatal("due mbsync message has no pending inbox move")
	}
	if s.count(`id:"w-trashed@x" and tag:um-pending-inbox-work`) != 0 {
		t.Fatal("woke an mbsync message out of Trash")
	}
	// Archive cleared unread when the snooze began, and waking leaves it so:
	// the push notifier only announces unread mail.
	if s.count(`tag:unread`) != 0 {
		t.Fatal("waking marked mail unread")
	}
	if got := snooze.Load(s.cfg.SnoozeFile()); !reflect.DeepEqual(got, entries[2:]) {
		t.Fatalf("state = %#v", got)
	}
	// The mover that follows in the same pass puts the file back in INBOX,
	// still read.
	if _, err := maildirmove.Run(context.Background(), s.nm, s.cfg); err != nil {
		t.Fatal(err)
	}
	if s.count(`id:"w-due@x" and path:account.work/INBOX/** and not tag:unread and not tag:/^um-pending-/`) != 1 {
		t.Fatal("the mover did not return the woken message to INBOX")
	}

	// Nothing is due any more, so a second pass changes nothing.
	if changed, err := s.wake(100); err != nil || changed != nil {
		t.Fatalf("second wake changed=%v err=%v", changed, err)
	}
}

// An account that cannot unarchive keeps its entries for a later pass without
// holding back the accounts that can.
func TestWakeKeepsTheEntriesOfAFailedAccount(t *testing.T) {
	s := newWakeStore(t)
	s.deliver("account.gmail/mail", "g-due@x", "gmail")
	s.deliver("account.bare/INBOX", "b-due@x", "bare")
	entries := []snooze.Entry{
		{Thread: "t1", IDs: []string{"g-due@x"}, Until: 1},
		{Thread: "t2", IDs: []string{"b-due@x"}, Until: 1},
	}
	if err := snooze.Save(s.cfg.SnoozeFile(), entries); err != nil {
		t.Fatal(err)
	}
	changed, err := s.wake(100)
	if err == nil || !strings.Contains(err.Error(), `bare: account "bare": folders.archive is required for unarchive`) {
		t.Fatalf("err = %v", err)
	}
	if !changed["gmail"] || s.count(`id:"g-due@x" and tag:inbox`) != 1 {
		t.Fatalf("the healthy account was not woken: %v", changed)
	}
	if got := snooze.Load(s.cfg.SnoozeFile()); !reflect.DeepEqual(got, entries[1:]) {
		t.Fatalf("state = %#v", got)
	}
}
