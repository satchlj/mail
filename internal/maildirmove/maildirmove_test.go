package maildirmove

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/satchlj/mail/internal/config"
	"github.com/satchlj/mail/internal/notmuch"
)

// store is a disposable maildir indexed by the real notmuch binary. The mover's
// contract is mostly notmuch query semantics, so a fake index would prove little.
type store struct {
	t   *testing.T
	cfg *config.Config
	nm  *notmuch.Client
}

// accounts covers the shapes the mover has to tell apart: a lieer account it
// never touches, two mbsync accounts that can share a message (one of them with
// Junk and Sent, for spam), and an mbsync account whose folders cannot express
// a move.
const accountsJSON = `[
	{"name":"gmail","kind":"lieer","tag":"gmail","lieer_dir":"account.gmail"},
	{"name":"migadu","kind":"mbsync","tag":"migadu","channel":"migadu",
	 "folders":{"inbox":"INBOX","archive":"Archive","trash":"Trash"}},
	{"name":"work","kind":"mbsync","tag":"work","channel":"work",
	 "folders":{"inbox":"INBOX","archive":"Archive","trash":"Trash","junk":"Junk","sent":"Sent"}},
	{"name":"partial","kind":"mbsync","tag":"partial","channel":"partial",
	 "folders":{"inbox":"INBOX"}}]`

func newStore(t *testing.T) *store {
	t.Helper()
	if _, err := exec.LookPath("notmuch"); err != nil {
		t.Skip("notmuch is not installed")
	}
	dir := t.TempDir()
	mail := filepath.Join(dir, "mail")
	for _, account := range []string{"migadu", "work", "partial"} {
		for _, folder := range []string{"INBOX", "Archive", "Trash", "Junk", "Sent"} {
			for _, sub := range []string{"cur", "new", "tmp"} {
				if err := os.MkdirAll(filepath.Join(mail, "account."+account, folder, sub), 0o755); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	notmuchConfig := filepath.Join(dir, "notmuch-config")
	// exclude_tags is set deliberately: every mover query must reach an excluded
	// message, so a trashed or spam-tagged message still gets its file moved.
	if err := os.WriteFile(notmuchConfig, []byte(fmt.Sprintf(
		"[database]\npath=%s\n\n[user]\nname=Test\nprimary_email=test@example.test\n\n[new]\ntags=unread\n\n[search]\nexclude_tags=deleted;spam\n", mail)), 0o644); err != nil {
		t.Fatal(err)
	}
	configPath := filepath.Join(dir, "config.json")
	if err := os.WriteFile(configPath, []byte(fmt.Sprintf(
		`{"instance":"t","mail_root":%q,"notmuch_config":%q,"state_dir":%q,"port":1,"accounts":%s}`,
		mail, notmuchConfig, filepath.Join(dir, "state"), accountsJSON)), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(configPath)
	if err != nil {
		t.Fatal(err)
	}
	return &store{t: t, cfg: cfg, nm: notmuch.NewClient(cfg.NotmuchConfig, os.Environ())}
}

// deliver writes one message and returns its absolute path. name carries the
// mbsync UID marker exactly as the real synchronizer writes it.
func (s *store) deliver(account, folder, sub, name, messageID string) string {
	s.t.Helper()
	path := filepath.Join(s.cfg.MailRoot, "account."+account, folder, sub, name)
	body := fmt.Sprintf("From: sender@example.test\nTo: test@example.test\nSubject: %s\nMessage-ID: <%s>\nDate: Thu, 1 Jan 2026 00:00:00 +0000\n\nbody\n", messageID, messageID)
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		s.t.Fatal(err)
	}
	return path
}

func (s *store) index() {
	s.t.Helper()
	if err := s.nm.New(context.Background()); err != nil {
		s.t.Fatalf("notmuch new: %v", err)
	}
}

func (s *store) tag(messageID string, add ...string) {
	s.t.Helper()
	if err := s.nm.Tag(context.Background(), []string{messageID}, add, nil); err != nil {
		s.t.Fatalf("notmuch tag: %v", err)
	}
}

func (s *store) count(query string) int {
	s.t.Helper()
	count, err := s.nm.Count(context.Background(), query)
	if err != nil {
		s.t.Fatalf("notmuch count %q: %v", query, err)
	}
	return count
}

// files lists every delivered file as a maildir-relative path.
func (s *store) files() []string {
	s.t.Helper()
	var found []string
	err := filepath.WalkDir(s.cfg.MailRoot, func(path string, entry os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			if entry.Name() == ".notmuch" {
				return filepath.SkipDir
			}
			return nil
		}
		relative, err := filepath.Rel(s.cfg.MailRoot, path)
		if err != nil {
			return err
		}
		found = append(found, relative)
		return nil
	})
	if err != nil {
		s.t.Fatal(err)
	}
	sort.Strings(found)
	return found
}

func (s *store) run() map[string]bool {
	s.t.Helper()
	moved, err := Run(context.Background(), s.nm, s.cfg)
	if err != nil {
		s.t.Fatalf("Run: %v", err)
	}
	return moved
}

func (s *store) account(name string) *config.Account { return s.cfg.AccountByName(name) }

func (s *store) pending(kind config.PendingKind, name string) string {
	return config.PendingTag(kind, s.account(name))
}

func TestRunArchivesFromNewStripsTheUIDMarkerAndClearsTheTag(t *testing.T) {
	s := newStore(t)
	s.deliver("migadu", "INBOX", "new", "100.1_1.host,U=17", "archive-me@example.test")
	s.index()
	s.tag("archive-me@example.test", s.pending(config.PendingArchive, "migadu"))

	if moved := s.run(); !reflect.DeepEqual(moved, map[string]bool{"migadu": true}) {
		t.Fatalf("moved = %#v", moved)
	}
	// notmuch new re-stamps a cur/ file that carries no maildir info section.
	want := []string{filepath.Join("account.migadu", "Archive", "cur", "100.1_1.host:2,")}
	if got := s.files(); !reflect.DeepEqual(got, want) {
		t.Fatalf("files = %q", got)
	}
	if left := s.count("tag:" + s.pending(config.PendingArchive, "migadu")); left != 0 {
		t.Fatalf("%d messages still pending", left)
	}
	if moved := s.run(); len(moved) != 0 {
		t.Fatalf("second run moved %#v", moved)
	}
	if got := s.files(); !reflect.DeepEqual(got, want) {
		t.Fatalf("second run changed files: %q", got)
	}
}

func TestRunMovesOnlyTheTaggedAccountsCopyOfASharedMessage(t *testing.T) {
	s := newStore(t)
	s.deliver("migadu", "INBOX", "cur", "200.1_1.host,U=3:2,S", "shared@example.test")
	s.deliver("work", "INBOX", "cur", "200.2_1.host,U=9:2,S", "shared@example.test")
	s.index()
	s.tag("shared@example.test", s.pending(config.PendingArchive, "migadu"))

	if moved := s.run(); !reflect.DeepEqual(moved, map[string]bool{"migadu": true}) {
		t.Fatalf("moved = %#v", moved)
	}
	want := []string{
		filepath.Join("account.migadu", "Archive", "cur", "200.1_1.host:2,S"),
		filepath.Join("account.work", "INBOX", "cur", "200.2_1.host,U=9:2,S"),
	}
	if got := s.files(); !reflect.DeepEqual(got, want) {
		t.Fatalf("files = %q", got)
	}
	// The shared notmuch entry keeps its work tags, so the pending tag may only
	// clear once migadu's own copy has left the inbox.
	if left := s.count("tag:" + s.pending(config.PendingArchive, "migadu")); left != 0 {
		t.Fatalf("%d messages still pending", left)
	}
}

func TestRunClearsTheTagWhenTheMoveAlreadyHappened(t *testing.T) {
	s := newStore(t)
	source := s.deliver("migadu", "INBOX", "cur", "300.1_1.host,U=4:2,S", "crashed@example.test")
	s.index()
	s.tag("crashed@example.test", s.pending(config.PendingArchive, "migadu"))
	// A run that moved the file and died before reindexing leaves notmuch
	// pointing at a path that is no longer there.
	destination := filepath.Join(s.cfg.MailRoot, "account.migadu", "Archive", "cur", "300.1_1.host:2,S")
	if err := os.Rename(source, destination); err != nil {
		t.Fatal(err)
	}

	if moved := s.run(); len(moved) != 0 {
		t.Fatalf("moved an already-moved message: %#v", moved)
	}
	want := []string{filepath.Join("account.migadu", "Archive", "cur", "300.1_1.host:2,S")}
	if got := s.files(); !reflect.DeepEqual(got, want) {
		t.Fatalf("files = %q", got)
	}
	if left := s.count("tag:" + s.pending(config.PendingArchive, "migadu")); left != 0 {
		t.Fatalf("%d messages still pending", left)
	}
}

func TestRunFinishesAHalfLinkedMoveWithoutLeavingADuplicate(t *testing.T) {
	s := newStore(t)
	source := s.deliver("migadu", "INBOX", "cur", "400.1_1.host,U=8:2,S", "halflinked@example.test")
	// A crash between the link and the unlink leaves both names on one inode.
	destination := filepath.Join(s.cfg.MailRoot, "account.migadu", "Archive", "cur", "400.1_1.host:2,S")
	if err := os.Link(source, destination); err != nil {
		t.Fatal(err)
	}
	s.index()
	s.tag("halflinked@example.test", s.pending(config.PendingArchive, "migadu"))

	if moved := s.run(); !reflect.DeepEqual(moved, map[string]bool{"migadu": true}) {
		t.Fatalf("moved = %#v", moved)
	}
	want := []string{filepath.Join("account.migadu", "Archive", "cur", "400.1_1.host:2,S")}
	if got := s.files(); !reflect.DeepEqual(got, want) {
		t.Fatalf("files = %q", got)
	}
	if left := s.count("tag:" + s.pending(config.PendingArchive, "migadu")); left != 0 {
		t.Fatalf("%d messages still pending", left)
	}
}

func TestTrashWinsOverArchiveAndReachesEveryFolder(t *testing.T) {
	s := newStore(t)
	s.deliver("migadu", "INBOX", "cur", "500.1_1.host,U=1:2,S", "conflicted@example.test")
	s.deliver("migadu", "Archive", "cur", "500.2_1.host,U=2:2,S", "conflicted-archive@example.test")
	s.index()
	s.tag("conflicted@example.test",
		s.pending(config.PendingArchive, "migadu"), s.pending(config.PendingTrash, "migadu"))
	s.tag("conflicted-archive@example.test", s.pending(config.PendingTrash, "migadu"))

	if moved := s.run(); !reflect.DeepEqual(moved, map[string]bool{"migadu": true}) {
		t.Fatalf("moved = %#v", moved)
	}
	want := []string{
		filepath.Join("account.migadu", "Trash", "cur", "500.1_1.host:2,S"),
		filepath.Join("account.migadu", "Trash", "cur", "500.2_1.host:2,S"),
	}
	if got := s.files(); !reflect.DeepEqual(got, want) {
		t.Fatalf("files = %q", got)
	}
	for _, kind := range []config.PendingKind{config.PendingArchive, config.PendingTrash} {
		if left := s.count("tag:" + s.pending(kind, "migadu")); left != 0 {
			t.Fatalf("%d messages still pending %s", left, kind)
		}
	}
}

func TestRunUnarchivesBackToTheInbox(t *testing.T) {
	s := newStore(t)
	s.deliver("migadu", "Archive", "cur", "600.1_1.host,U=6:2,S", "unarchive-me@example.test")
	s.index()
	s.tag("unarchive-me@example.test", s.pending(config.PendingInbox, "migadu"))

	if moved := s.run(); !reflect.DeepEqual(moved, map[string]bool{"migadu": true}) {
		t.Fatalf("moved = %#v", moved)
	}
	want := []string{filepath.Join("account.migadu", "INBOX", "cur", "600.1_1.host:2,S")}
	if got := s.files(); !reflect.DeepEqual(got, want) {
		t.Fatalf("files = %q", got)
	}
	if left := s.count("tag:" + s.pending(config.PendingInbox, "migadu")); left != 0 {
		t.Fatalf("%d messages still pending", left)
	}
}

func TestPendingIntentSurvivesAnAccountThatCannotExpressIt(t *testing.T) {
	s := newStore(t)
	s.deliver("partial", "INBOX", "cur", "700.1_1.host,U=7:2,S", "nowhere@example.test")
	s.index()
	s.tag("nowhere@example.test", s.pending(config.PendingArchive, "partial"))

	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(nil) })
	if moved := s.run(); len(moved) != 0 {
		t.Fatalf("moved = %#v", moved)
	}
	if got := s.files(); !reflect.DeepEqual(got, []string{filepath.Join("account.partial", "INBOX", "cur", "700.1_1.host,U=7:2,S")}) {
		t.Fatalf("files = %q", got)
	}
	// The intent is kept, not silently dropped: fixing folders.archive applies it.
	if left := s.count("tag:" + s.pending(config.PendingArchive, "partial")); left != 1 {
		t.Fatalf("pending count = %d", left)
	}
	if !strings.Contains(logged.String(), `account "partial" has no folders.archive`) {
		t.Fatalf("log = %q", logged.String())
	}
}

func TestQueriesForASampleAccount(t *testing.T) {
	s := newStore(t)
	account := s.account("migadu")
	cases := []struct{ got, want string }{
		{moveQuery(account, config.PendingTrash),
			"tag:um-pending-trash-migadu and path:account.migadu/** and not path:account.migadu/Trash/**"},
		{moveQuery(account, config.PendingArchive),
			"tag:um-pending-archive-migadu and not tag:um-pending-trash-migadu and path:account.migadu/INBOX/**"},
		{moveQuery(account, config.PendingInbox),
			"tag:um-pending-inbox-migadu and path:account.migadu/Archive/**"},
		{residualQuery(account, config.PendingTrash),
			"tag:um-pending-trash-migadu and not (path:account.migadu/** and not path:account.migadu/Trash/**)"},
		{residualQuery(account, config.PendingArchive),
			"tag:um-pending-archive-migadu and not path:account.migadu/INBOX/**"},
		{residualQuery(account, config.PendingInbox),
			"tag:um-pending-inbox-migadu and not path:account.migadu/Archive/**"},
	}
	for _, testCase := range cases {
		if testCase.got != testCase.want {
			t.Fatalf("query = %q want %q", testCase.got, testCase.want)
		}
	}
}

func TestValidateActionAndIDQuery(t *testing.T) {
	s := newStore(t)
	if err := ValidateAction(s.account("migadu"), ActionTrash); err != nil {
		t.Fatal(err)
	}
	err := ValidateAction(s.account("partial"), ActionArchive)
	var configErr ConfigError
	if !errorAs(err, &configErr) || !strings.Contains(err.Error(), "folders.archive is required for archive") {
		t.Fatalf("error = %v", err)
	}
	query, err := IDQuery([]string{"a@b", "c@d"})
	if err != nil || query != `(id:"a@b" or id:"c@d")` {
		t.Fatalf("query=%q err=%v", query, err)
	}
	if _, err := IDQuery([]string{`bad"id`}); err == nil {
		t.Fatal("expected an invalid message id error")
	}
}

func errorAs(err error, target *ConfigError) bool {
	value, ok := err.(ConfigError)
	if ok {
		*target = value
	}
	return ok
}

func TestSpamMovesEveryNonJunkFolderButSentIntoJunk(t *testing.T) {
	s := newStore(t)
	s.deliver("work", "INBOX", "cur", "800.1_1.host,U=1:2,S", "spam-inbox@example.test")
	s.deliver("work", "Archive", "cur", "800.2_1.host,U=2:2,S", "spam-archive@example.test")
	s.deliver("work", "Trash", "cur", "800.3_1.host,U=3:2,S", "spam-trash@example.test")
	// Our own reply in a reported conversation stays in Sent.
	s.deliver("work", "Sent", "cur", "800.4_1.host,U=4:2,S", "our-reply@example.test")
	s.index()
	for _, id := range []string{"spam-inbox@example.test", "spam-archive@example.test", "spam-trash@example.test", "our-reply@example.test"} {
		s.tag(id, s.pending(config.PendingJunk, "work"))
	}

	if moved := s.run(); !reflect.DeepEqual(moved, map[string]bool{"work": true}) {
		t.Fatalf("moved = %#v", moved)
	}
	want := []string{
		filepath.Join("account.work", "Junk", "cur", "800.1_1.host:2,S"),
		filepath.Join("account.work", "Junk", "cur", "800.2_1.host:2,S"),
		filepath.Join("account.work", "Junk", "cur", "800.3_1.host:2,S"),
		filepath.Join("account.work", "Sent", "cur", "800.4_1.host,U=4:2,S"),
	}
	if got := s.files(); !reflect.DeepEqual(got, want) {
		t.Fatalf("files = %q", got)
	}
	// The Sent message can never move, so its tag clears as satisfied rather
	// than lingering for every later run.
	if left := s.count("tag:" + s.pending(config.PendingJunk, "work")); left != 0 {
		t.Fatalf("%d messages still pending junk", left)
	}
}

func TestNotSpamReturnsJunkToTheInboxThroughTheAPIIntent(t *testing.T) {
	s := newStore(t)
	s.deliver("work", "INBOX", "cur", "900.1_1.host,U=1:2,S", "roundtrip@example.test")
	s.index()
	work := s.account("work")
	ctx := context.Background()

	if changed, err := Mark(ctx, s.nm, work, []string{"roundtrip@example.test"}, ActionSpam); err != nil || !changed {
		t.Fatalf("spam changed=%v err=%v", changed, err)
	}
	s.run()
	if got := s.files(); !reflect.DeepEqual(got, []string{filepath.Join("account.work", "Junk", "cur", "900.1_1.host:2,S")}) {
		t.Fatalf("after spam files = %q", got)
	}
	if changed, err := Mark(ctx, s.nm, work, []string{"roundtrip@example.test"}, ActionNotSpam); err != nil || !changed {
		t.Fatalf("not spam changed=%v err=%v", changed, err)
	}
	s.run()
	if got := s.files(); !reflect.DeepEqual(got, []string{filepath.Join("account.work", "INBOX", "cur", "900.1_1.host:2,S")}) {
		t.Fatalf("after not spam files = %q", got)
	}
	for _, kind := range []config.PendingKind{config.PendingJunk, config.PendingInbox} {
		if left := s.count("tag:" + s.pending(kind, "work")); left != 0 {
			t.Fatalf("%d messages still pending %s", left, kind)
		}
	}

	// Spam then "not spam" before any sync cancels: nothing moves and no
	// pending tag is left behind.
	if _, err := Mark(ctx, s.nm, work, []string{"roundtrip@example.test"}, ActionSpam); err != nil {
		t.Fatal(err)
	}
	if changed, err := Mark(ctx, s.nm, work, []string{"roundtrip@example.test"}, ActionNotSpam); err != nil || !changed {
		t.Fatalf("withdrawal changed=%v err=%v", changed, err)
	}
	if left := s.count("tag:" + s.pending(config.PendingJunk, "work") + " or tag:" + s.pending(config.PendingInbox, "work")); left != 0 {
		t.Fatalf("cancelled actions left %d pending tags", left)
	}
	if moved := s.run(); len(moved) != 0 {
		t.Fatalf("cancelled actions moved %#v", moved)
	}
}

// A raw tag request can record contradicting intent. Junk's sources are
// "everywhere but Junk", so without a winner the moves would alternate.
func TestConflictingJunkIntentConvergesInOneRun(t *testing.T) {
	s := newStore(t)
	s.deliver("work", "INBOX", "cur", "1000.1_1.host,U=1:2,S", "junk-and-trash@example.test")
	s.deliver("work", "Archive", "cur", "1000.2_1.host,U=2:2,S", "junk-and-inbox@example.test")
	s.index()
	s.tag("junk-and-trash@example.test", s.pending(config.PendingJunk, "work"), s.pending(config.PendingTrash, "work"))
	s.tag("junk-and-inbox@example.test", s.pending(config.PendingJunk, "work"), s.pending(config.PendingInbox, "work"))

	s.run()
	want := []string{
		filepath.Join("account.work", "Junk", "cur", "1000.2_1.host:2,S"),
		filepath.Join("account.work", "Trash", "cur", "1000.1_1.host:2,S"),
	}
	if got := s.files(); !reflect.DeepEqual(got, want) {
		t.Fatalf("files = %q", got)
	}
	for _, kind := range []config.PendingKind{config.PendingJunk, config.PendingTrash, config.PendingInbox} {
		if left := s.count("tag:" + s.pending(kind, "work")); left != 0 {
			t.Fatalf("%d messages still pending %s", left, kind)
		}
	}
	if moved := s.run(); len(moved) != 0 {
		t.Fatalf("second run moved %#v", moved)
	}
}

func TestJunkQueriesAndValidation(t *testing.T) {
	s := newStore(t)
	work := s.account("work")
	const source = "path:account.work/** and not path:account.work/Junk/** and not path:account.work/Sent/**"
	cases := []struct{ got, want string }{
		{moveQuery(work, config.PendingJunk), "tag:um-pending-junk-work and " + source},
		{residualQuery(work, config.PendingJunk), "tag:um-pending-junk-work and not (" + source + ")"},
		{moveQuery(work, config.PendingInbox), "tag:um-pending-inbox-work and (path:account.work/Archive/** or path:account.work/Junk/**)"},
		{residualQuery(work, config.PendingInbox), "tag:um-pending-inbox-work and not (path:account.work/Archive/** or path:account.work/Junk/**)"},
		{SpamSourceTerm(s.account("gmail")), "not tag:sent and not tag:draft"},
	}
	for _, testCase := range cases {
		if testCase.got != testCase.want {
			t.Fatalf("query = %q want %q", testCase.got, testCase.want)
		}
	}
	if err := ValidateAction(work, ActionSpam); err != nil {
		t.Fatal(err)
	}
	if err := ValidateAction(work, ActionNotSpam); err != nil {
		t.Fatal(err)
	}
	if err := ValidateAction(s.account("migadu"), ActionSpam); err == nil || !strings.Contains(err.Error(), "folders.junk is required for spam") {
		t.Fatalf("error = %v", err)
	}
}
