package mailsync

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/satchlj/mail/internal/atomicfile"
	"github.com/satchlj/mail/internal/blocklist"
	"github.com/satchlj/mail/internal/config"
	"github.com/satchlj/mail/internal/maildirmove"
	"github.com/satchlj/mail/internal/notmuch"
	"github.com/satchlj/mail/internal/queries"
)

type countingNotifier struct{ calls int }

func (n *countingNotifier) NotifyNewMessages(context.Context, *config.Config, []string, *int, *int) error {
	n.calls++
	return nil
}

// The screener runs after indexing, under the mutation lock, before the
// notifier; a lieer account it changed is pushed at once.
func TestScreenerRunsUnderTheLockBeforeNotifyAndPushesGmail(t *testing.T) {
	path, cfg := writeConfig(t)
	mutationLock := filepath.Join(cfg.StateDir, "lock")
	runner := &fakeRunner{}
	notifier := &countingNotifier{}
	var screened []string
	app := &App{
		Home: "/home", Runner: runner, Notifier: notifier, Now: fixedClock(), LoadConfig: config.Load,
		Revision: func(context.Context, []string) *int { return nil },
		Screener: func(_ context.Context, _ *config.Config, account *config.Account, _ []string) (bool, error) {
			if !heldElsewhere(t, mutationLock) {
				t.Errorf("screener for %s ran without the mutation lock", account.Name)
			}
			if notifier.calls != len(screened) {
				t.Errorf("notifier ran before the screener for %s", account.Name)
			}
			screened = append(screened, account.Name)
			return true, nil
		},
	}
	if code := app.Run(context.Background(), []string{"--config", path, "all"}, &strings.Builder{}); code != ExitOK {
		t.Fatalf("exit = %d", code)
	}
	var argv []string
	for _, call := range runner.calls {
		argv = append(argv, filepath.Base(call.argv[0])+" "+strings.Join(call.argv[1:], " "))
	}
	want := []string{"gmi sync", "notmuch new", "gmi push", "mbsync -c " + cfg.Accounts[1].MBSyncConfig + " channel", "notmuch new"}
	if !reflect.DeepEqual(argv, want) {
		t.Fatalf("argv = %q", argv)
	}
	if runner.calls[2].cwd != filepath.Join(cfg.MailRoot, "account.gmail") {
		t.Fatalf("gmi push cwd = %q", runner.calls[2].cwd)
	}
	if !reflect.DeepEqual(screened, []string{"gmail", "migadu"}) || notifier.calls != 2 {
		t.Fatalf("screened=%q notifier calls=%d", screened, notifier.calls)
	}
}

// A failed screen may have left blocked mail in the inbox, so it must not be
// announced; the error surfaces without changing the account's sync status.
func TestScreenerFailureSkipsTheNotifierAndIsReported(t *testing.T) {
	path, cfg := writeConfig(t)
	runner := &fakeRunner{}
	notifier := &countingNotifier{}
	app := &App{
		Home: "/home", Runner: runner, Notifier: notifier, Now: fixedClock(), LoadConfig: config.Load,
		Revision: func(context.Context, []string) *int { return nil },
		Screener: func(context.Context, *config.Config, *config.Account, []string) (bool, error) {
			return false, errors.New("index is busy")
		},
	}
	var stderr strings.Builder
	if code := app.Run(context.Background(), []string{"--config", path, "gmail"}, &stderr); code != ExitFailed {
		t.Fatalf("exit = %d", code)
	}
	if notifier.calls != 0 {
		t.Fatalf("notifier ran %d times after a failed screen", notifier.calls)
	}
	if !strings.Contains(stderr.String(), "gmail: screen blocked senders: index is busy") {
		t.Fatalf("stderr = %q", stderr.String())
	}
	for _, call := range runner.calls {
		if call.argv[0] == "gmi" && call.argv[1] == "push" {
			t.Fatal("pushed although the screen failed")
		}
	}
	data, _ := os.ReadFile(cfg.StatusFile())
	if !strings.Contains(string(data), `"last_exit": 0`) {
		t.Fatalf("status = %s", data)
	}
	last, _ := os.ReadFile(filepath.Join(cfg.StateDir, "last-gmail.log"))
	if !strings.Contains(string(last), "index is busy") {
		t.Fatalf("account log = %q", last)
	}
}

// screenStore is a disposable maildir indexed by the real notmuch binary, since
// the screener is mostly notmuch query semantics.
type screenStore struct {
	t   *testing.T
	cfg *config.Config
	nm  *notmuch.Client
}

func newScreenStore(t *testing.T) *screenStore {
	t.Helper()
	if _, err := exec.LookPath("notmuch"); err != nil {
		t.Skip("notmuch is not installed")
	}
	dir := t.TempDir()
	mail := filepath.Join(dir, "mail")
	for _, folder := range []string{"account.gmail/mail", "account.work/INBOX", "account.work/Junk", "account.work/Sent"} {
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
		{"name":"work","kind":"mbsync","tag":"work","channel":"work","folders":{"inbox":"INBOX","junk":"Junk","sent":"Sent"}}]}`,
		mail, notmuchConfig, filepath.Join(dir, "state"))), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	store := &screenStore{t: t, cfg: cfg, nm: notmuch.NewClient(cfg.NotmuchConfig, os.Environ())}
	if err := store.nm.New(context.Background()); err != nil {
		t.Fatal(err)
	}
	return store
}

// deliver writes and indexes one message, tagged the way its account's
// synchronizer would leave it.
func (s *screenStore) deliver(account, from, messageID string) {
	s.t.Helper()
	folder := "account.work/INBOX"
	tags := []string{"work"}
	if account == "gmail" {
		folder, tags = "account.gmail/mail", []string{"gmail", "inbox"}
	}
	body := fmt.Sprintf("From: %s\nTo: me@example.test\nSubject: %s\nMessage-ID: <%s>\nDate: Thu, 1 Jan 2026 00:00:00 +0000\n\nbody\n", from, messageID, messageID)
	if err := os.WriteFile(filepath.Join(s.cfg.MailRoot, folder, "cur", messageID+":2,"), []byte(body), 0o644); err != nil {
		s.t.Fatal(err)
	}
	if err := s.nm.New(context.Background()); err != nil {
		s.t.Fatal(err)
	}
	if err := s.nm.Tag(context.Background(), []string{messageID}, tags, nil); err != nil {
		s.t.Fatal(err)
	}
}

func (s *screenStore) block(patterns ...string) {
	s.t.Helper()
	overlay := s.cfg.LoadOverlay()
	for _, pattern := range patterns {
		overlay.BlockedSenders = append(overlay.BlockedSenders, config.BlockedSender{Pattern: pattern, CreatedAt: 1})
	}
	if err := atomicfile.WriteJSON(s.cfg.SettingsFile(), overlay, 0o644); err != nil {
		s.t.Fatal(err)
	}
}

func (s *screenStore) screen(account string) bool {
	s.t.Helper()
	changed, err := Screen(context.Background(), s.nm, s.cfg, s.cfg.AccountByName(account))
	if err != nil {
		s.t.Fatalf("Screen(%s): %v", account, err)
	}
	return changed
}

func (s *screenStore) count(query string) int {
	s.t.Helper()
	count, err := s.nm.Count(context.Background(), query)
	if err != nil {
		s.t.Fatalf("count %q: %v", query, err)
	}
	return count
}

func TestScreenJunksOnlyNewMailFromBlockedSendersAndNeverRejunks(t *testing.T) {
	s := newScreenStore(t)
	s.deliver("gmail", "Spammer <deals@spam.test>", "old-gmail@x")
	s.deliver("work", "deals@spam.test", "old-work@x")
	s.block("*@spam.test")

	// The first screen only records where it starts: old mail is the user's
	// to settle with apply_existing, not the screener's.
	if s.screen("gmail") || s.screen("work") {
		t.Fatal("first screen changed mail")
	}
	if s.count("tag:spam") != 0 {
		t.Fatal("first screen junked existing mail")
	}

	s.deliver("gmail", "Spammer <deals@spam.test>", "new-gmail@x")
	s.deliver("gmail", "Friend <friend@ok.test>", "friend-gmail@x")
	s.deliver("work", "Spam Sub <x@mail.spam.test>", "subdomain-work@x")
	s.deliver("work", "Spammer <deals@spam.test>", "new-work@x")
	if !s.screen("gmail") || !s.screen("work") {
		t.Fatal("screen reported no change")
	}
	// Gmail gets exactly Gmail's report-spam tags and nothing else.
	if s.count(`id:"new-gmail@x" and tag:spam and not tag:inbox`) != 1 || s.count(`id:"friend-gmail@x" and tag:inbox and not tag:spam`) != 1 {
		t.Fatal("gmail screening tagged the wrong messages")
	}
	if s.count(`id:"new-gmail@x" and tag:um-pending-junk-gmail`) != 0 {
		t.Fatal("screener added a non-spam tag to a Gmail message")
	}
	junk := "tag:" + config.PendingTag(config.PendingJunk, s.cfg.AccountByName("work"))
	if s.count(`id:"new-work@x" and `+junk) != 1 || s.count(`id:"subdomain-work@x" and `+junk) != 0 || s.count(`id:"old-work@x" and `+junk) != 0 {
		t.Fatal("work screening tagged the wrong messages")
	}
	// Screened mail has left the inbox the push notifier selects from.
	predicate := queries.InboxPredicate(s.cfg)
	if s.count(`(id:"new-gmail@x" or id:"new-work@x") and (`+predicate+`)`) != 0 {
		t.Fatal("screened mail is still eligible for a push notification")
	}

	// "Not spam" changes the message again; the screener must leave it alone.
	gmail := s.cfg.AccountByName("gmail")
	if _, err := maildirmove.Mark(context.Background(), s.nm, gmail, []string{"new-gmail@x"}, maildirmove.ActionNotSpam); err != nil {
		t.Fatal(err)
	}
	if s.screen("gmail") {
		t.Fatal("screener junked a restored message again")
	}
	if s.count(`id:"new-gmail@x" and tag:inbox and not tag:spam`) != 1 {
		t.Fatal("restored message was junked again")
	}
	state := blocklist.LoadScreenerState(s.cfg.ScreenerFile())
	if !state.SkippedSet()["new-gmail@x"] || !state.SkippedSet()["new-work@x"] {
		t.Fatalf("skip list = %q", state.Skipped)
	}
}

func TestScreenRestartsItsCursorWhenTheDatabaseIsRebuilt(t *testing.T) {
	s := newScreenStore(t)
	s.block("*@spam.test")
	s.screen("gmail")
	state := blocklist.LoadScreenerState(s.cfg.ScreenerFile())
	state.UUID = "an-older-database"
	state.Revisions["gmail"] = 0
	state.Skip("kept@x")
	if err := state.Save(s.cfg.ScreenerFile()); err != nil {
		t.Fatal(err)
	}
	s.deliver("gmail", "deals@spam.test", "after-rebuild@x")
	// Revision 0 of another database says nothing about this one, so this is
	// a first run again rather than a screen of everything since 0.
	if s.screen("gmail") || s.count("tag:spam") != 0 {
		t.Fatal("screened against a stale cursor")
	}
	state = blocklist.LoadScreenerState(s.cfg.ScreenerFile())
	if state.UUID == "an-older-database" || !state.SkippedSet()["kept@x"] {
		t.Fatalf("state = %#v", state)
	}
}

func TestScreenWithEmptyBlocklistOnlyAdvances(t *testing.T) {
	s := newScreenStore(t)
	s.screen("work")
	s.deliver("work", "deals@spam.test", "unblocked@x")
	if s.screen("work") {
		t.Fatal("an empty blocklist changed mail")
	}
	// Blocking afterwards does not reach back past the advanced cursor.
	s.block("*@spam.test")
	if s.screen("work") {
		t.Fatal("screen reached mail indexed before the block")
	}
}

func TestConfirmInScopeDropsHitsTheScopeExcludes(t *testing.T) {
	s := newScreenStore(t)
	s.deliver("work", "deals@spam.test", "in-scope@x")
	s.deliver("work", "deals@spam.test", "trashed@x")
	work := s.cfg.AccountByName("work")
	pendingTrash := config.PendingTag(config.PendingTrash, work)
	if err := s.nm.Tag(context.Background(), []string{"trashed@x"}, []string{pendingTrash}, nil); err != nil {
		t.Fatal(err)
	}
	// Xapian 2.0-2.1 can return an excluded message from the ranged screen
	// query; the confirmation must drop it so the screener never junks mail
	// the user already trashed.
	scope := "(" + queries.Build(s.cfg)["work"]["all"] + ") and " + maildirmove.SpamSourceTerm(work)
	got, err := confirmInScope(context.Background(), s.nm, []string{"in-scope@x", "trashed@x"}, scope)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "in-scope@x" {
		t.Fatalf("confirmed %q", got)
	}
}
