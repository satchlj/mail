package mailapi

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/satchlj/mail/internal/blocklist"
)

func blockedPatternsOf(t *testing.T, response map[string]any) []string {
	t.Helper()
	entries, ok := response["blocked"].([]any)
	if !ok {
		t.Fatalf("response = %v", response)
	}
	patterns := make([]string, 0, len(entries))
	for _, entry := range entries {
		patterns = append(patterns, entry.(map[string]any)["pattern"].(string))
	}
	return patterns
}

func TestBlocklistAddListRemoveKeepsOtherSettings(t *testing.T) {
	s, _ := testServer(t, ModeNormal)
	h := s.Handler()
	if err := os.WriteFile(s.Config.SettingsFile(), []byte(`{"accounts":{"gmail":{"label":"Personal"}},"future":{"keep":1}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1000, 0)
	s.now = func() time.Time { return now }

	w := request(t, h, "POST", "/api/blocklist", strings.NewReader(`{"patterns":["X.com","bob@y.com","x.com"]}`), nil)
	if w.Code != 200 {
		t.Fatalf("add = %d %s", w.Code, w.Body.String())
	}
	added := decodeMap(t, w)
	// Added together, so the later entry counts as newer.
	if got := blockedPatternsOf(t, added); !reflect.DeepEqual(got, []string{"bob@y.com", "*@x.com"}) || added["moved"] != float64(0) {
		t.Fatalf("add response = %v", added)
	}
	now = time.Unix(2000, 0)
	if w := request(t, h, "POST", "/api/blocklist", strings.NewReader(`{"patterns":["*.z.com","bob@y.com"]}`), nil); w.Code != 200 {
		t.Fatalf("second add = %d %s", w.Code, w.Body.String())
	}
	listed := decodeMap(t, request(t, h, "GET", "/api/blocklist", nil, nil))
	if got := blockedPatternsOf(t, listed); !reflect.DeepEqual(got, []string{"*@*.z.com", "bob@y.com", "*@x.com"}) {
		t.Fatalf("list = %v", got)
	}
	first := listed["blocked"].([]any)[0].(map[string]any)
	if first["created_at"] != float64(2000) {
		t.Fatalf("created_at = %v", first)
	}

	for body, status := range map[string]int{
		`{"patterns":["*"]}`:         400,
		`{"patterns":["*@*"]}`:       400,
		`{"patterns":["a b@x.com"]}`: 400,
		`{"patterns":"x.com"}`:       422,
		`{}`:                         422,
	} {
		if w := request(t, h, "POST", "/api/blocklist", strings.NewReader(body), nil); w.Code != status {
			t.Fatalf("%s = %d %s", body, w.Code, w.Body.String())
		}
	}

	removed := decodeMap(t, request(t, h, "DELETE", "/api/blocklist", strings.NewReader(`{"patterns":["x.com"]}`), nil))
	if got := blockedPatternsOf(t, removed); !reflect.DeepEqual(got, []string{"*@*.z.com", "bob@y.com"}) {
		t.Fatalf("after delete = %v", got)
	}
	// A settings write must not drop the blocklist, and a blocklist write must
	// not drop settings, known or unknown.
	if w := request(t, h, "PUT", "/api/settings", strings.NewReader(`{"default_from":"gmail"}`), nil); w.Code != 200 {
		t.Fatalf("settings = %d %s", w.Code, w.Body.String())
	}
	var stored map[string]any
	data, _ := os.ReadFile(s.Config.SettingsFile())
	if err := json.Unmarshal(data, &stored); err != nil {
		t.Fatal(err)
	}
	accounts := stored["accounts"].(map[string]any)
	if accounts["gmail"].(map[string]any)["label"] != "Personal" || stored["future"] == nil || stored["default_from"] != "gmail" || len(stored["blocked_senders"].([]any)) != 2 {
		t.Fatalf("settings = %s", data)
	}
}

// blockFake answers notmuch show with one blocked and one ordinary sender per
// account and logs every call.
func blockFake(t *testing.T, s *Server) string {
	t.Helper()
	logPath := filepath.Join(t.TempDir(), "notmuch.log")
	installNotmuchScript(t, s, fmt.Sprintf(`
printf '%%s\n' "$*" >> %q
if [ "$1" = count ] && [ "$2" = --lastmod ]; then printf '2\tuuid\t9\n'; exit 0; fi
if [ "$1" = count ]; then printf '1\n'; exit 0; fi
if [ "$1" = show ]; then
  case "$*" in
    *"tag:gmail"*) printf '[[[{"id":"g-spam","headers":{"From":"Deals <deals@spam.test>"}},[]]],[[{"id":"g-ok","headers":{"From":"friend@ok.test"}},[]]]]\n' ;;
    *"tag:work"*) printf '[[[{"id":"w-spam","headers":{"From":"x@SPAM.test"}},[]]]]\n' ;;
    *) printf '[]\n' ;;
  esac
  exit 0
fi
if [ "$1" = tag ]; then exit 0; fi
exit 9
`, logPath))
	return logPath
}

func TestBlocklistApplyExistingReportsLiveMailAsSpam(t *testing.T) {
	s, _ := testServer(t, ModeNormal)
	logPath := blockFake(t, s)
	sync := newFakeSync(t, s)
	w := request(t, s.Handler(), "POST", "/api/blocklist", strings.NewReader(`{"patterns":["spam.test"],"apply_existing":true}`), nil)
	if w.Code != 200 {
		t.Fatalf("add = %d %s", w.Code, w.Body.String())
	}
	if response := decodeMap(t, w); response["moved"] != float64(2) {
		t.Fatalf("response = %v", response)
	}
	text := readLog(t, logPath)
	for _, want := range []string{
		// Candidates are live, not yet spam, prefiltered by sender, and never
		// our own sent mail.
		`show --format=json --include-html --exclude=false --body=false --entire-thread=false -- ((tag:gmail and not tag:trash and not tag:spam) and not tag:sent and not tag:draft) and (from:"spam.test")`,
		`tag +spam -inbox -- (id:"g-spam") and not tag:sent and not tag:draft`,
		`tag +um-pending-junk-work -um-pending-archive-work -um-pending-trash-work -- (id:"w-spam") and path:account.work/** and not path:account.work/Junk/**`,
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in log:\n%s", want, text)
		}
	}
	if strings.Contains(text, "g-ok") {
		t.Fatalf("an unblocked sender was tagged:\n%s", text)
	}
	if argv := sync.next(time.Second); argv[len(argv)-1] != "all" {
		t.Fatalf("sync argv = %v", argv)
	}
}

// Declining to move existing mail must stick: the screener would otherwise
// junk that mail the next time any of its tags changed.
func TestBlocklistWithoutApplyExistingShieldsExistingMailFromTheScreener(t *testing.T) {
	s, _ := testServer(t, ModeNormal)
	logPath := blockFake(t, s)
	sync := newFakeSync(t, s)
	w := request(t, s.Handler(), "POST", "/api/blocklist", strings.NewReader(`{"patterns":["*@spam.test"],"apply_existing":false}`), nil)
	if w.Code != 200 {
		t.Fatalf("add = %d %s", w.Code, w.Body.String())
	}
	if response := decodeMap(t, w); response["moved"] != float64(0) {
		t.Fatalf("response = %v", response)
	}
	if text := readLog(t, logPath); strings.Contains(text, "tag ") {
		t.Fatalf("mail was tagged:\n%s", text)
	}
	if got := blocklist.LoadScreenerState(s.Config.ScreenerFile()).Skipped; !reflect.DeepEqual(got, []string{"g-spam", "w-spam"}) {
		t.Fatalf("skipped = %q", got)
	}
	sync.quiet(100 * time.Millisecond)
}

func TestNotSpamShieldsRestoredMailFromTheScreener(t *testing.T) {
	s, _ := testServer(t, ModeNormal)
	mailboxFake(t, s, `*"path:account.work/Junk/**"*) printf '1\n' ;;`)
	newFakeSync(t, s)
	if w := request(t, s.Handler(), "POST", "/api/notspam", strings.NewReader(`{"ids":["w1"]}`), nil); w.Code != 200 {
		t.Fatalf("notspam = %d %s", w.Code, w.Body.String())
	}
	if got := blocklist.LoadScreenerState(s.Config.ScreenerFile()).Skipped; !reflect.DeepEqual(got, []string{"w1"}) {
		t.Fatalf("skipped = %q", got)
	}
}

func TestSpamOnAnAccountWithoutJunkFailsBeforeMutation(t *testing.T) {
	s, _ := testServer(t, ModeNormal)
	delete(s.Config.AccountByName("work").Folders, "junk")
	logPath := mailboxFake(t, s, "")
	w := request(t, s.Handler(), "POST", "/api/spam", strings.NewReader(`{"threads":["abc"]}`), nil)
	if w.Code != 400 || !strings.Contains(w.Body.String(), "folders.junk is required for spam") {
		t.Fatalf("spam = %d %s", w.Code, w.Body.String())
	}
	if text := readLog(t, logPath); strings.Contains(text, "tag ") {
		t.Fatalf("partially applied:\n%s", text)
	}
}
