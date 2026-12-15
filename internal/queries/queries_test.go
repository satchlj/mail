package queries

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/satchlj/mail/internal/config"
)

func testConfig(t *testing.T, folders string) *config.Config {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	data := `{"instance":"t","mail_root":"/tmp/m","notmuch_config":"/tmp/n","state_dir":"/tmp/s","port":1,"accounts":[{"name":"gmail","kind":"lieer","tag":"gmail","lieer_dir":"account.gmail"},{"name":"migadu","kind":"mbsync","tag":"migadu","channel":"migadu","folders":` + folders + `}]}`
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestBuildExactFullQueries(t *testing.T) {
	cfg := testConfig(t, `{"inbox":"INBOX","archive":"Archive","sent":"Sent","drafts":"Drafts","junk":"Junk","trash":"Trash"}`)
	got := Build(cfg)
	wantGmail := map[string]string{
		"inbox": "tag:gmail and tag:inbox and not tag:trash and not tag:spam", "unread": "tag:gmail and tag:unread and not tag:trash and not tag:spam",
		"flagged": "tag:gmail and tag:flagged and not tag:trash", "sent": "tag:gmail and tag:sent", "drafts": "tag:gmail and tag:draft and not tag:trash",
		"trash": "tag:gmail and tag:trash", "spam": "tag:gmail and tag:spam", "all": "tag:gmail and not tag:trash and not tag:spam",
	}
	if !reflect.DeepEqual(got["gmail"], wantGmail) {
		t.Fatalf("gmail = %#v", got["gmail"])
	}
	const (
		live        = "not tag:deleted and not folder:account.migadu/Trash and not folder:account.migadu/Junk and not tag:um-pending-trash-migadu and not tag:um-pending-junk-migadu"
		inboxTerm   = "((folder:account.migadu/INBOX and not tag:um-pending-archive-migadu and not tag:um-pending-trash-migadu and not tag:um-pending-junk-migadu) or tag:um-pending-inbox-migadu)"
		spamTerm    = "((folder:account.migadu/Junk and not tag:um-pending-archive-migadu and not tag:um-pending-inbox-migadu and not tag:um-pending-trash-migadu) or tag:um-pending-junk-migadu)"
		migaduInbox = "tag:migadu and " + inboxTerm + " and not tag:deleted"
	)
	wantMigadu := map[string]string{
		"inbox":   migaduInbox,
		"unread":  "tag:migadu and tag:unread and " + live,
		"flagged": "tag:migadu and tag:flagged and " + live,
		"all":     "tag:migadu and " + live,
		"sent":    "tag:migadu and folder:account.migadu/Sent and not tag:um-pending-trash-migadu", "drafts": "tag:migadu and folder:account.migadu/Drafts and not tag:um-pending-trash-migadu",
		"archive": "tag:migadu and ((folder:account.migadu/Archive and not tag:um-pending-inbox-migadu and not tag:um-pending-trash-migadu and not tag:um-pending-junk-migadu) or tag:um-pending-archive-migadu)",
		"trash":   "tag:migadu and (((folder:account.migadu/Trash or tag:deleted) and not tag:um-pending-junk-migadu) or tag:um-pending-trash-migadu)",
		"junk":    "tag:migadu and folder:account.migadu/Junk",
		"spam":    "tag:migadu and " + spamTerm,
	}
	if !reflect.DeepEqual(got["migadu"], wantMigadu) {
		t.Fatalf("migadu = %#v", got["migadu"])
	}
	wantUnifiedInbox := "(tag:gmail and tag:inbox and not tag:trash and not tag:spam) or (" + migaduInbox + ")"
	if got["unified"]["inbox"] != wantUnifiedInbox {
		t.Fatalf("unified inbox = %q", got["unified"]["inbox"])
	}
	if got["unified"]["spam"] != "(tag:gmail and tag:spam) or (tag:migadu and "+spamTerm+")" {
		t.Fatalf("unified spam = %q", got["unified"]["spam"])
	}
	if got["unified"]["unread"] != "tag:unread" {
		t.Fatalf("unified unread = %q", got["unified"]["unread"])
	}
	if got["unified"]["flagged"] != "(tag:gmail or tag:migadu) and tag:flagged and not tag:deleted and not tag:trash" {
		t.Fatalf("unified flagged = %q", got["unified"]["flagged"])
	}
	if got := InboxPredicate(cfg); got != "tag:inbox or (tag:migadu and "+inboxTerm+")" {
		t.Fatalf("predicate = %q", got)
	}
}

func TestMBSyncFolderValuesWithQuerySyntaxAreQuoted(t *testing.T) {
	cfg := testConfig(t, `{"inbox":"Primary Mail","sent":"Sent Items","archive":"Project \"Alpha\"\\Back","trash":"Deleted (old)"}`)
	got := Build(cfg)["migadu"]
	const inboxTerm = `((folder:"account.migadu/Primary Mail" and not tag:um-pending-archive-migadu and not tag:um-pending-trash-migadu) or tag:um-pending-inbox-migadu)`
	if got["inbox"] != `tag:migadu and `+inboxTerm+` and not tag:deleted` {
		t.Fatalf("inbox=%q", got["inbox"])
	}
	if got["sent"] != `tag:migadu and folder:"account.migadu/Sent Items" and not tag:um-pending-trash-migadu` {
		t.Fatalf("sent=%q", got["sent"])
	}
	if got["archive"] != `tag:migadu and ((folder:"account.migadu/Project ""Alpha""\Back" and not tag:um-pending-inbox-migadu and not tag:um-pending-trash-migadu) or tag:um-pending-archive-migadu)` {
		t.Fatalf("archive=%q", got["archive"])
	}
	if got["trash"] != `tag:migadu and (folder:"account.migadu/Deleted (old)" or tag:deleted or tag:um-pending-trash-migadu)` {
		t.Fatalf("trash=%q", got["trash"])
	}
	if got := InboxPredicate(cfg); got != `tag:inbox or (tag:migadu and `+inboxTerm+`)` {
		t.Fatalf("predicate=%q", got)
	}
}

func TestMBSyncWithoutOptionalFolders(t *testing.T) {
	got := Build(testConfig(t, `{"inbox":"INBOX"}`))["migadu"]
	// A pending-trash tag still hides a message from the live views even when
	// this account has no trash folder for mail-sync to move it to.
	if got["unread"] != "tag:migadu and tag:unread and not tag:deleted and not tag:um-pending-trash-migadu" ||
		got["all"] != "tag:migadu and not tag:deleted and not tag:um-pending-trash-migadu" {
		t.Fatalf("queries = %#v", got)
	}
	for _, key := range []string{"sent", "drafts", "archive", "trash", "junk", "spam"} {
		if _, ok := got[key]; ok {
			t.Fatalf("unexpected %s query", key)
		}
	}
}

func TestInboxPredicateDegenerate(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "c.json")
	_ = os.WriteFile(path, []byte(`{"instance":"t","mail_root":"/m","notmuch_config":"/n","state_dir":"/s","accounts":[]}`), 0o644)
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if InboxPredicate(cfg) != "" {
		t.Fatal("expected empty predicate")
	}
}
