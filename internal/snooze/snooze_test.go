package snooze

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestLoadTreatsMissingCorruptAndEmptyEntriesAsNoSnoozes(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "snooze.json")
	if entries := Load(path); entries == nil || len(entries) != 0 {
		t.Fatalf("missing file loaded as %#v", entries)
	}
	if err := os.WriteFile(path, []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	if entries := Load(path); entries == nil || len(entries) != 0 {
		t.Fatalf("corrupt file loaded as %#v", entries)
	}
	if err := os.WriteFile(path, []byte(`[{"thread":"a","ids":[],"until":5},{"thread":"b","ids":["m"],"until":6}]`), 0o644); err != nil {
		t.Fatal(err)
	}
	if entries := Load(path); !reflect.DeepEqual(entries, []Entry{{Thread: "b", IDs: []string{"m"}, Until: 6}}) {
		t.Fatalf("entries = %#v", entries)
	}
}

func TestSaveWritesAListAndRoundTrips(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "snooze.json")
	if err := Save(path, nil); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(path); string(data) != "[]\n" {
		t.Fatalf("empty state = %q", data)
	}
	want := []Entry{{Thread: "t1", IDs: []string{"a", "b"}, Until: 100}}
	if err := Save(path, want); err != nil {
		t.Fatal(err)
	}
	if got := Load(path); !reflect.DeepEqual(got, want) {
		t.Fatalf("round trip = %#v", got)
	}
}

func TestAddKeepsOneEntryPerThreadAndOneSnoozePerMessage(t *testing.T) {
	entries := Add(nil, Entry{Thread: "t1", IDs: []string{"a", "b", "a"}, Until: 100})
	entries = Add(entries, Entry{Thread: "t2", IDs: []string{"c"}, Until: 200})
	if want := []Entry{
		{Thread: "t1", IDs: []string{"a", "b"}, Until: 100},
		{Thread: "t2", IDs: []string{"c"}, Until: 200},
	}; !reflect.DeepEqual(entries, want) {
		t.Fatalf("entries = %#v", entries)
	}
	// Snoozing more of t1 merges into its entry with the new time; "c" moving
	// to t1 (threads merged) leaves t2 empty, so it goes.
	entries = Add(entries, Entry{Thread: "t1", IDs: []string{"b", "c", "d"}, Until: 300})
	if want := []Entry{{Thread: "t1", IDs: []string{"a", "b", "c", "d"}, Until: 300}}; !reflect.DeepEqual(entries, want) {
		t.Fatalf("merged entries = %#v", entries)
	}
	if got := Add(entries, Entry{Thread: "t3", Until: 1}); !reflect.DeepEqual(got, entries) {
		t.Fatalf("an entry without messages was recorded: %#v", got)
	}
}

func TestCancelRemovesMessagesAndDropsEmptyEntries(t *testing.T) {
	entries := []Entry{
		{Thread: "t1", IDs: []string{"a", "b"}, Until: 100},
		{Thread: "t2", IDs: []string{"c"}, Until: 200},
	}
	got, changed := Cancel(entries, []string{"b", "c", "zzz"})
	if !changed || !reflect.DeepEqual(got, []Entry{{Thread: "t1", IDs: []string{"a"}, Until: 100}}) {
		t.Fatalf("cancel = %#v changed=%v", got, changed)
	}
	if !reflect.DeepEqual(entries[0].IDs, []string{"a", "b"}) {
		t.Fatalf("cancel mutated its input: %#v", entries)
	}
	if _, changed := Cancel(entries, []string{"zzz"}); changed {
		t.Fatal("cancelling an unsnoozed message reported a change")
	}
}

func TestDueAndByThread(t *testing.T) {
	entries := []Entry{
		{Thread: "early", IDs: []string{"a"}, Until: 99},
		{Thread: "now", IDs: []string{"b"}, Until: 100},
		{Thread: "later", IDs: []string{"c"}, Until: 101},
	}
	due, pending := Due(entries, 100)
	if !reflect.DeepEqual(due, entries[:2]) || !reflect.DeepEqual(pending, entries[2:]) {
		t.Fatalf("due=%#v pending=%#v", due, pending)
	}
	if got := ByThread(entries); !reflect.DeepEqual(got, map[string]int64{"early": 99, "now": 100, "later": 101}) {
		t.Fatalf("by thread = %#v", got)
	}
}

func TestCancelMessagesWritesOnlyOnChange(t *testing.T) {
	path := filepath.Join(t.TempDir(), "snooze.json")
	if err := CancelMessages(path, []string{"a"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("a no-op cancel created the file: %v", err)
	}
	if err := Save(path, []Entry{{Thread: "t1", IDs: []string{"a", "b"}, Until: 100}}); err != nil {
		t.Fatal(err)
	}
	if err := CancelMessages(path, []string{"a"}); err != nil {
		t.Fatal(err)
	}
	if got := Load(path); !reflect.DeepEqual(got, []Entry{{Thread: "t1", IDs: []string{"b"}, Until: 100}}) {
		t.Fatalf("after cancel = %#v", got)
	}
}
