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

	"github.com/satchlj/mail/internal/snooze"
)

// snoozeNow is the fixed clock the snooze tests validate "until" against.
var snoozeNow = time.Unix(1_800_000_000, 0)

// snoozeFake installs a notmuch fake for the snooze handlers. Thread abc holds
// dup and g1 (gmail) and dup and w1 (work); thread def holds x9 (gmail). Every
// count reports one message, so each mbsync action has something to move.
func snoozeFake(t *testing.T, s *Server) string {
	t.Helper()
	s.now = func() time.Time { return snoozeNow }
	logPath := filepath.Join(t.TempDir(), "notmuch.log")
	installNotmuchScript(t, s, fmt.Sprintf(`
printf '%%s\n' "$*" >> %q
if [ "$1" = count ]; then printf '1\n'; exit 0; fi
if [ "$1" = search ]; then
  case "$*" in
    *"--output=threads"*)
      case "$*" in *'id:"x9"'*) printf '["abc","def"]\n' ;; *) printf '["abc"]\n' ;; esac ;;
    *"--output=messages"*"thread:def and"*) printf '["x9"]\n' ;;
    *"--output=messages"*"thread:abc and"*)
      case "$*" in *'id:"w1"'*) printf '["dup","g1","w1"]\n' ;; *) printf '["g1"]\n' ;; esac ;;
    *"--output=messages"*"thread:abc"*) printf '["dup","g1","w1"]\n' ;;
    *"--output=messages"*"tag:gmail"*)
      case "$*" in *'id:"w1"'*) printf '["dup","g1"]\n' ;; *'id:"x9"'*) printf '["g1","x9"]\n' ;; *) printf '[]\n' ;; esac ;;
    *"--output=messages"*"tag:work"*)
      case "$*" in *'id:"w1"'*) printf '["dup","w1"]\n' ;; *) printf '[]\n' ;; esac ;;
    *) printf '[]\n' ;;
  esac
  exit 0
fi
if [ "$1" = tag ]; then exit 0; fi
exit 9
`, logPath))
	return logPath
}

func writeSnoozes(t *testing.T, s *Server, entries ...snooze.Entry) {
	t.Helper()
	if err := snooze.Save(s.Config.SnoozeFile(), entries); err != nil {
		t.Fatal(err)
	}
}

func TestSnoozeValidatesUntilBeforeTouchingMail(t *testing.T) {
	s, _ := testServer(t, ModeNormal)
	logPath := snoozeFake(t, s)
	now := snoozeNow.Unix()
	latest := snoozeNow.AddDate(5, 0, 0).Unix()
	cases := []struct{ body, typ string }{
		{`{"threads":["abc"]}`, `"type":"missing"`},
		{`{"threads":["abc"],"until":null}`, `"type":"int_type"`},
		{`{"threads":["abc"],"until":"tomorrow"}`, `"type":"int_type"`},
		{`{"threads":["abc"],"until":1.5}`, `"type":"int_type"`},
		{fmt.Sprintf(`{"threads":["abc"],"until":%d}`, now), `"type":"greater_than"`},
		{fmt.Sprintf(`{"threads":["abc"],"until":%d}`, latest+1), `"type":"less_than_equal"`},
		{`{"threads":"abc","until":1900000000}`, `"type":"list_type"`},
	}
	for _, tc := range cases {
		w := request(t, s.Handler(), "POST", "/api/snooze", strings.NewReader(tc.body), nil)
		if w.Code != 422 || !strings.Contains(w.Body.String(), tc.typ) {
			t.Fatalf("%s => %d %s", tc.body, w.Code, w.Body.String())
		}
	}
	w := request(t, s.Handler(), "POST", "/api/snooze", strings.NewReader(`{"threads":["abc"]}`), nil)
	if detail := decodeMap(t, w)["detail"].([]any)[0].(map[string]any); !reflect.DeepEqual(detail["loc"], []any{"body", "until"}) {
		t.Fatalf("detail = %v", detail)
	}
	if _, err := os.Stat(logPath); !os.IsNotExist(err) {
		t.Fatalf("a rejected snooze ran notmuch: %v", err)
	}
	if _, err := os.Stat(s.Config.SnoozeFile()); !os.IsNotExist(err) {
		t.Fatalf("a rejected snooze wrote state: %v", err)
	}
	// The upper bound itself is allowed.
	if w := request(t, s.Handler(), "POST", "/api/snooze", strings.NewReader(fmt.Sprintf(`{"threads":["abc"],"until":%d}`, latest)), nil); w.Code != 200 {
		t.Fatalf("five years ahead => %d %s", w.Code, w.Body.String())
	}
}

// A snooze is an archive: the same intent is recorded, the same syncs queued,
// and the same response returned, plus the wake time. Its entry replaces any
// earlier snooze of the same messages.
func TestSnoozeArchivesAndRecordsOneEntryPerThread(t *testing.T) {
	s, _ := testServer(t, ModeNormal)
	logPath := snoozeFake(t, s)
	sync := newFakeSync(t, s)
	writeSnoozes(t, s,
		snooze.Entry{Thread: "abc", IDs: []string{"dup"}, Until: 1},
		snooze.Entry{Thread: "old", IDs: []string{"w1", "keep"}, Until: 2},
	)
	until := snoozeNow.Unix() + 3600
	w := request(t, s.Handler(), "POST", "/api/snooze", strings.NewReader(fmt.Sprintf(`{"threads":["abc"],"until":%d}`, until)), nil)
	if w.Code != 200 {
		t.Fatalf("snooze=%d %s", w.Code, w.Body.String())
	}
	if response := decodeMap(t, w); !reflect.DeepEqual(response, map[string]any{"ok": true, "gmail": true, "work": true, "until": float64(until)}) {
		t.Fatalf("response=%v", response)
	}
	text := readLog(t, logPath)
	for _, want := range []string{
		`tag -unread -um-pending-inbox-work -- (id:"dup" or id:"w1")`,
		`tag +um-pending-archive-work -- (id:"dup" or id:"w1") and path:account.work/INBOX/**`,
		`tag -inbox -unread -- id:"dup" or id:"g1"`,
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in log:\n%s", want, text)
		}
	}
	want := []snooze.Entry{
		{Thread: "old", IDs: []string{"keep"}, Until: 2},
		{Thread: "abc", IDs: []string{"dup", "g1", "w1"}, Until: until},
	}
	if got := snooze.Load(s.Config.SnoozeFile()); !reflect.DeepEqual(got, want) {
		t.Fatalf("state = %#v", got)
	}
	if argv := sync.next(time.Second); argv[len(argv)-1] != "all" {
		t.Fatalf("snooze sync argv=%v", argv)
	}
}

func TestSnoozeGroupsBareIDsByThread(t *testing.T) {
	s, _ := testServer(t, ModeNormal)
	snoozeFake(t, s)
	newFakeSync(t, s)
	until := snoozeNow.Unix() + 60
	w := request(t, s.Handler(), "POST", "/api/snooze", strings.NewReader(fmt.Sprintf(`{"ids":["g1","x9"],"until":%d}`, until)), nil)
	if w.Code != 200 {
		t.Fatalf("snooze=%d %s", w.Code, w.Body.String())
	}
	if response := decodeMap(t, w); response["gmail"] != true || response["work"] != false {
		t.Fatalf("response=%v", response)
	}
	want := []snooze.Entry{
		{Thread: "abc", IDs: []string{"g1"}, Until: until},
		{Thread: "def", IDs: []string{"x9"}, Until: until},
	}
	if got := snooze.Load(s.Config.SnoozeFile()); !reflect.DeepEqual(got, want) {
		t.Fatalf("state = %#v", got)
	}
}

// Every explicit mailbox action ends the snooze on what it touches, which is
// how "Undo" and "Move to inbox" cancel one; tagging does not.
func TestMailboxActionsCancelSnoozesAndTaggingDoesNot(t *testing.T) {
	for _, endpoint := range []string{"archive", "unarchive", "trash", "spam", "notspam", "tag"} {
		t.Run(endpoint, func(t *testing.T) {
			s, _ := testServer(t, ModeNormal)
			snoozeFake(t, s)
			newFakeSync(t, s)
			before := []snooze.Entry{
				{Thread: "abc", IDs: []string{"dup", "g1", "w1"}, Until: 100},
				{Thread: "zzz", IDs: []string{"other"}, Until: 200},
			}
			writeSnoozes(t, s, before...)
			w := request(t, s.Handler(), "POST", "/api/"+endpoint, strings.NewReader(`{"ids":["w1","dup"],"add":["flagged"]}`), nil)
			if w.Code != 200 {
				t.Fatalf("%s=%d %s", endpoint, w.Code, w.Body.String())
			}
			want := []snooze.Entry{
				{Thread: "abc", IDs: []string{"g1"}, Until: 100},
				{Thread: "zzz", IDs: []string{"other"}, Until: 200},
			}
			if endpoint == "tag" {
				want = before
			}
			if got := snooze.Load(s.Config.SnoozeFile()); !reflect.DeepEqual(got, want) {
				t.Fatalf("state after %s = %#v", endpoint, got)
			}
		})
	}
}

func TestSearchAndThreadCarrySnoozedUntilOnlyWhenSnoozed(t *testing.T) {
	s, _ := testServer(t, ModeNormal)
	h := s.Handler()
	searchRow := func() map[string]any {
		var rows []map[string]any
		w := request(t, h, "GET", "/api/search?q=*", nil, nil)
		if err := json.Unmarshal(w.Body.Bytes(), &rows); err != nil || len(rows) != 1 {
			t.Fatalf("search=%s", w.Body.String())
		}
		return rows[0]
	}
	if _, ok := searchRow()["snoozed_until"]; ok {
		t.Fatal("unsnoozed search row carries snoozed_until")
	}
	if _, ok := decodeMap(t, request(t, h, "GET", "/api/thread/abc", nil, nil))["snoozed_until"]; ok {
		t.Fatal("unsnoozed thread carries snoozed_until")
	}

	writeSnoozes(t, s,
		snooze.Entry{Thread: "abc", IDs: []string{"m1"}, Until: 1_900_000_000},
		snooze.Entry{Thread: "other", IDs: []string{"m2"}, Until: 5},
	)
	if row := searchRow(); row["snoozed_until"] != float64(1_900_000_000) || row["in_inbox"] != true {
		t.Fatalf("search row = %v", row)
	}
	if thread := decodeMap(t, request(t, h, "GET", "/api/thread/abc", nil, nil)); thread["snoozed_until"] != float64(1_900_000_000) {
		t.Fatalf("thread = %v", thread)
	}
}
