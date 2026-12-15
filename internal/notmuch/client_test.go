package notmuch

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
)

func fakeClient(t *testing.T) (*Client, string, string) {
	t.Helper()
	dir := t.TempDir()
	capture := filepath.Join(dir, "capture")
	input := filepath.Join(dir, "input")
	script := filepath.Join(dir, "notmuch")
	body := `#!/bin/sh
: > "$CAPTURE"
printf '%s\n' "$NOTMUCH_CONFIG" >> "$CAPTURE"
for arg in "$@"; do printf '%s\n' "$arg" >> "$CAPTURE"; done
if [ "$1" = insert ]; then cat > "$INPUT"; fi
if [ "$1" = count ] && [ "${2:-}" = --lastmod ]; then printf '12\tuuid\t34\n'; exit 0; fi
if [ "$1" = count ]; then printf '7\n'; exit 0; fi
if [ "$1" = search ] && printf '%s\n' "$@" | grep -q -- --output=files; then printf '["/tmp/message"]\n'; exit 0; fi
if [ "$1" = search ]; then printf '["one","two"]\n'; exit 0; fi
if [ "$1" = fail ]; then printf 'broken command\n' >&2; exit 9; fi
printf '{}\n'
`
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	client := NewClient("/instance/notmuch", []string{"CAPTURE=" + capture, "INPUT=" + input})
	client.Binary = script
	return client, capture, input
}

func captured(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
}

func TestSearchExactArgumentsAndEnvironment(t *testing.T) {
	client, capture, _ := fakeClient(t)
	result, err := client.Search(context.Background(), "tag:inbox", 50, 3, "summary", true)
	if err != nil || string(result) != "[\"one\",\"two\"]\n" {
		t.Fatalf("result=%q err=%v", result, err)
	}
	want := []string{"/instance/notmuch", "search", "--format=json", "--output=summary", "--exclude=true", "--limit=50", "--offset=3", "--sort=newest-first", "--", "tag:inbox"}
	if got := captured(t, capture); !reflect.DeepEqual(got, want) {
		t.Fatalf("argv = %#v, want %#v", got, want)
	}
	if _, err := client.Search(context.Background(), "tag:inbox", 50, 3, "summary", false); err != nil {
		t.Fatal(err)
	}
	want[4] = "--exclude=false"
	if got := captured(t, capture); !reflect.DeepEqual(got, want) {
		t.Fatalf("unexcluded argv = %#v, want %#v", got, want)
	}
}

// Exclusion must never be inherited from search.exclude_tags: a targeted
// id:/thread: lookup for a message a preset listed has to keep resolving.
func TestTargetedLookupsDisableExclusion(t *testing.T) {
	client, capture, _ := fakeClient(t)
	for _, tc := range []struct {
		name string
		call func() error
		want []string
	}{
		{"show thread", func() error {
			_, err := client.ShowThread(context.Background(), "abc")
			return err
		}, []string{"show", "--format=json", "--include-html", "--exclude=false", "--entire-thread=true", "--", `thread:"abc"`}},
		{"show message", func() error {
			_, err := client.ShowMessage(context.Background(), "m1", true)
			return err
		}, []string{"show", "--format=json", "--include-html", "--exclude=false", "--entire-thread=false", "--", `id:"m1"`}},
		{"show message headers only", func() error {
			_, err := client.ShowMessage(context.Background(), "m1", false)
			return err
		}, []string{"show", "--format=json", "--include-html", "--exclude=false", "--body=false", "--entire-thread=false", "--", `id:"m1"`}},
		{"show query", func() error {
			_, err := client.ShowQuery(context.Background(), `thread:"abc"`, false, true)
			return err
		}, []string{"show", "--format=json", "--include-html", "--exclude=false", "--entire-thread=false", "--", `thread:"abc"`}},
		{"get part", func() error {
			_, err := client.GetPart(context.Background(), "m1", 3)
			return err
		}, []string{"show", "--exclude=false", "--part=3", "--", `id:"m1"`}},
		{"message files", func() error {
			_, err := client.MessageFiles(context.Background(), `id:"m1"`)
			return err
		}, []string{"search", "--format=json", "--output=files", "--exclude=false", "--", `id:"m1"`}},
		{"count", func() error {
			_, err := client.Count(context.Background(), `id:"m1"`)
			return err
		}, []string{"count", "--exclude=false", "--", `id:"m1"`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.call(); err != nil {
				t.Fatal(err)
			}
			want := append([]string{"/instance/notmuch"}, tc.want...)
			if got := captured(t, capture); !reflect.DeepEqual(got, want) {
				t.Fatalf("argv = %#v, want %#v", got, want)
			}
		})
	}
}

func TestSortedSearchAndAddressExactArguments(t *testing.T) {
	client, capture, _ := fakeClient(t)
	if _, err := client.SearchSorted(context.Background(), "lastmod:2..", 50, 0, "messages", "oldest-first", true); err != nil {
		t.Fatal(err)
	}
	want := []string{"/instance/notmuch", "search", "--format=json", "--output=messages", "--exclude=true", "--limit=50", "--offset=0", "--sort=oldest-first", "--", "lastmod:2.."}
	if got := captured(t, capture); !reflect.DeepEqual(got, want) {
		t.Fatalf("sorted argv=%#v", got)
	}
	if _, err := client.Address(context.Background(), "recipients", "tag:sent"); err != nil {
		t.Fatal(err)
	}
	want = []string{"/instance/notmuch", "address", "--format=json", "--deduplicate=address", "--output=recipients", "--", "tag:sent"}
	if got := captured(t, capture); !reflect.DeepEqual(got, want) {
		t.Fatalf("address argv=%#v", got)
	}
}

func TestRevisionCountChangedIDsAndFiles(t *testing.T) {
	client, capture, _ := fakeClient(t)
	revision, err := client.Revision(context.Background())
	if err != nil || revision.Count != 12 || revision.UUID != "uuid" || revision.Revision != 34 {
		t.Fatalf("revision=%+v err=%v", revision, err)
	}
	count, err := client.Count(context.Background(), "*")
	if err != nil || count != 7 {
		t.Fatalf("count=%d err=%v", count, err)
	}
	if got := captured(t, capture); !reflect.DeepEqual(got, []string{"/instance/notmuch", "count", "--exclude=false", "--", "*"}) {
		t.Fatalf("message count argv=%#v", got)
	}
	threadCount, err := client.CountOutput(context.Background(), "tag:unread", "threads", true)
	if err != nil || threadCount != 7 {
		t.Fatalf("thread count=%d err=%v", threadCount, err)
	}
	if got := captured(t, capture); !reflect.DeepEqual(got, []string{"/instance/notmuch", "count", "--exclude=true", "--output=threads", "--", "tag:unread"}) {
		t.Fatalf("thread count argv=%#v", got)
	}
	ids, err := client.ChangedMessageIDs(context.Background(), 10, 100)
	if err != nil || !reflect.DeepEqual(ids, []string{"one", "two"}) {
		t.Fatalf("ids=%v err=%v", ids, err)
	}
	files, err := client.MessageFiles(context.Background(), `id:"x"`)
	if err != nil || !reflect.DeepEqual(files, []string{"/tmp/message"}) {
		t.Fatalf("files=%v err=%v", files, err)
	}
}

func TestTagInsertAndIDValidation(t *testing.T) {
	client, capture, input := fakeClient(t)
	if err := client.Tag(context.Background(), []string{"a", "b"}, []string{"inbox"}, []string{"unread"}); err != nil {
		t.Fatal(err)
	}
	want := []string{"/instance/notmuch", "tag", "+inbox", "-unread", "--", `id:"a" or id:"b"`}
	if got := captured(t, capture); !reflect.DeepEqual(got, want) {
		t.Fatalf("tag argv = %#v", got)
	}
	raw := []byte("Subject: test\n\nbody")
	if err := client.Insert(context.Background(), raw, "account/INBOX", []string{"work"}, []string{"new"}); err != nil {
		t.Fatal(err)
	}
	gotInput, _ := os.ReadFile(input)
	if !reflect.DeepEqual(gotInput, raw) {
		t.Fatalf("input = %q", gotInput)
	}
	if _, err := client.ShowMessage(context.Background(), `bad"id`, true); err == nil {
		t.Fatal("expected invalid id error")
	}
}

func TestQueryTermConditionallyQuotesAndEscapes(t *testing.T) {
	for _, tc := range []struct {
		prefix string
		value  string
		want   string
	}{
		{"folder", "account.work/INBOX", "folder:account.work/INBOX"},
		{"folder", "account.work/Sent Items", `folder:"account.work/Sent Items"`},
		{"folder", `account.work/Project "Alpha"`, `folder:"account.work/Project ""Alpha"""`},
		{"folder", `account.work/Back\Slash`, `folder:"account.work/Back\Slash"`},
		{"path", "account.work/Sent Items/**", `path:"account.work/Sent Items/**"`},
		{"folder", "account.work/(old)", `folder:"account.work/(old)"`},
	} {
		if got := QueryTerm(tc.prefix, tc.value); got != tc.want {
			t.Errorf("QueryTerm(%q, %q) = %q, want %q", tc.prefix, tc.value, got, tc.want)
		}
	}
}

func TestQueryTermMatchesRealNotmuchFoldersAndPaths(t *testing.T) {
	binary, err := exec.LookPath("notmuch")
	if err != nil {
		t.Skip("notmuch is not installed")
	}

	dir := t.TempDir()
	mailRoot := filepath.Join(dir, "mail")
	folders := []string{
		"account.work/Sent Items",
		`account.work/Quote"Slash\Box`,
	}
	for i, folder := range folders {
		cur := filepath.Join(mailRoot, filepath.FromSlash(folder), "cur")
		if err := os.MkdirAll(cur, 0o755); err != nil {
			t.Fatal(err)
		}
		message := fmt.Sprintf("From: sender@example.test\nTo: reader@example.test\nSubject: folder %d\nMessage-ID: <folder-%d@example.test>\nDate: Mon, 1 Jan 2024 00:00:00 +0000\n\nbody\n", i, i)
		if err := os.WriteFile(filepath.Join(cur, "message"), []byte(message), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	configPath := filepath.Join(dir, "notmuch-config")
	config := fmt.Sprintf("[database]\npath=%s\n[user]\nname=Test\nprimary_email=reader@example.test\n[new]\ntags=new\n", mailRoot)
	if err := os.WriteFile(configPath, []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
	client := NewClient(configPath, nil)
	client.Binary = binary
	if err := client.New(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, folder := range folders {
		t.Run(folder, func(t *testing.T) {
			for _, term := range []string{
				QueryTerm("folder", folder),
				QueryTerm("path", folder+"/**"),
			} {
				count, err := client.Count(context.Background(), term)
				if err != nil {
					t.Fatalf("count %q: %v", term, err)
				}
				if count != 1 {
					t.Fatalf("count %q = %d, want 1", term, count)
				}
			}
		})
	}
}

func TestCommandErrorIncludesStderr(t *testing.T) {
	client, _, _ := fakeClient(t)
	_, err := client.run(context.Background(), nil, 0, "fail")
	var commandErr *Error
	if !errors.As(err, &commandErr) || commandErr.Stderr != "broken command" {
		t.Fatalf("error = %#v", err)
	}
}
