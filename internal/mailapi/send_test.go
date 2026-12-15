package mailapi

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/satchlj/mail/internal/flock"
	mailmessage "github.com/satchlj/mail/internal/message"
)

func multipartRequest(t *testing.T, fields map[string]string, files []struct {
	name, contentType string
	data              []byte
}) (*bytes.Buffer, string) {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for key, value := range fields {
		if err := mw.WriteField(key, value); err != nil {
			t.Fatal(err)
		}
	}
	for _, file := range files {
		h := textproto.MIMEHeader{}
		h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="attachments"; filename=%q`, file.name))
		if file.contentType != "" {
			h.Set("Content-Type", file.contentType)
		}
		part, err := mw.CreatePart(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := part.Write(file.data); err != nil {
			t.Fatal(err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	return &body, mw.FormDataContentType()
}

type trackingReadCloser struct {
	reader io.Reader
	reads  int
	closed bool
}

func (r *trackingReadCloser) Read(p []byte) (int, error) {
	r.reads++
	return r.reader.Read(p)
}
func (r *trackingReadCloser) Close() error {
	r.closed = true
	return nil
}

func TestSendMultipartLimitAndCleanup(t *testing.T) {
	t.Run("declared oversized body is rejected before reading", func(t *testing.T) {
		s, _ := testServer(t, ModeNormal)
		body := &trackingReadCloser{reader: strings.NewReader("not read")}
		req := httptest.NewRequest(http.MethodPost, "/api/send", body)
		req.Header.Set("Content-Type", "multipart/form-data; boundary=x")
		req.ContentLength = maxSendMultipartBytes + 1
		w := httptest.NewRecorder()
		s.Handler().ServeHTTP(w, req)
		if w.Code != http.StatusRequestEntityTooLarge || !strings.Contains(w.Body.String(), "64 MiB") {
			t.Fatalf("oversized=%d %s", w.Code, w.Body.String())
		}
		if body.reads != 0 || !body.closed {
			t.Fatalf("body reads=%d closed=%v", body.reads, body.closed)
		}
	})

	t.Run("unknown length is bounded", func(t *testing.T) {
		body, contentType := multipartRequest(t, map[string]string{"account": strings.Repeat("x", 512)}, nil)
		req := httptest.NewRequest(http.MethodPost, "/api/send", body)
		req.Header.Set("Content-Type", contentType)
		req.ContentLength = -1
		w := httptest.NewRecorder()
		if err := parseSendMultipart(w, req, 128); !errors.Is(err, errSendMultipartTooLarge) {
			t.Fatalf("parse error = %v", err)
		}
		if req.MultipartForm != nil {
			_ = req.MultipartForm.RemoveAll()
		}
	})

	t.Run("temporary files are removed after parsed request", func(t *testing.T) {
		tmp := t.TempDir()
		t.Setenv("TMPDIR", tmp)
		s, _ := testServer(t, ModeNormal)
		body, contentType := multipartRequest(t, map[string]string{"to": "person@example.com"}, []struct {
			name, contentType string
			data              []byte
		}{{"large.bin", "application/octet-stream", bytes.Repeat([]byte("x"), multipartMemoryBytes+1)}})
		w := request(t, s.Handler(), http.MethodPost, "/api/send", body, map[string]string{"Content-Type": contentType})
		if w.Code != http.StatusUnprocessableEntity {
			t.Fatalf("validation=%d %s", w.Code, w.Body.String())
		}
		matches, err := filepath.Glob(filepath.Join(tmp, "multipart-*"))
		if err != nil || len(matches) != 0 {
			t.Fatalf("multipart temporary files remain: %v err=%v", matches, err)
		}
	})
}

func setTransport(t *testing.T, s *Server, accountName string, exit int) (capture, meta string) {
	t.Helper()
	dir := t.TempDir()
	capture = filepath.Join(dir, "message.eml")
	meta = filepath.Join(dir, "meta")
	script := filepath.Join(dir, "transport")
	body := fmt.Sprintf("#!/bin/sh\nprintf '%%s|%%s' \"$1\" \"$SEND_MARKER\" > %q\ncat > %q\nexit %d\n", meta, capture, exit)
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	account := s.Config.AccountByName(accountName)
	account.SendArgv = []string{script, "{mail_root}"}
	s.Notmuch.Env = append(s.Notmuch.Env, "SEND_MARKER=configured-env")
	return capture, meta
}

func TestSendNormalPreservesHeadersReplyAttachmentArgvEnvAndTriggersLieer(t *testing.T) {
	s, _ := testServer(t, ModeNormal)
	s.Config.AccountByName("gmail").DisplayName = "Sender Name"
	capture, meta := setTransport(t, s, "gmail", 0)
	sync := newFakeSync(t, s)
	body, contentType := multipartRequest(t, map[string]string{"account": "a@example.com", "to": " one@example.com, two@example.com, ", "cc": "cc@example.com", "bcc": "hidden@example.com", "subject": "subject", "body": "hello", "in_reply_to": "m1"}, []struct {
		name, contentType string
		data              []byte
	}{{"note.txt", "invalid", []byte("attachment")}})
	w := request(t, s.Handler(), http.MethodPost, "/api/send", body, map[string]string{"Content-Type": contentType})
	if w.Code != 200 {
		t.Fatalf("send=%d %s", w.Code, w.Body.String())
	}
	raw, _ := os.ReadFile(capture)
	parsed, err := mailmessage.ParseOriginal(raw)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Headers.Get("From") != "Sender Name <a@example.com>" || parsed.Headers.Get("To") != "one@example.com, two@example.com" || parsed.Headers.Get("Cc") != "cc@example.com" || parsed.Headers.Get("Bcc") != "hidden@example.com" {
		t.Fatalf("headers=%v", parsed.Headers)
	}
	if parsed.Headers.Get("In-Reply-To") != "<m1>" || parsed.Headers.Get("References") != "<m1>" {
		t.Fatalf("reply headers=%v", parsed.Headers)
	}
	if !strings.HasSuffix(parsed.Headers.Get("Message-ID"), "@example.com>") || parsed.Headers.Get("Date") == "" {
		t.Fatalf("date/message-id=%v", parsed.Headers)
	}
	if parsed.Plain != "hello" || len(parsed.Attachments) != 1 || parsed.Attachments[0].MediaType != "text/plain" || string(parsed.Attachments[0].Data) != "attachment" {
		t.Fatalf("mime=%+v", parsed)
	}
	metadata, _ := os.ReadFile(meta)
	if string(metadata) != s.Config.MailRoot+"|configured-env" {
		t.Fatalf("argv/env=%q", metadata)
	}
	if argv := sync.next(time.Second); argv[len(argv)-1] != "gmail" {
		t.Fatalf("sync argv=%v", argv)
	}
}

func TestSendAcceptsFormURLEncodedWithoutAttachments(t *testing.T) {
	s, _ := testServer(t, ModeNormal)
	capture, _ := setTransport(t, s, "gmail", 0)
	s.startDetached = func([]string) (int, error) { return 0, nil }
	body := strings.NewReader("account=gmail&to=b%40example.com&subject=form&body=hello+form")
	w := request(t, s.Handler(), http.MethodPost, "/api/send", body, map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	if w.Code != 200 {
		t.Fatalf("send=%d %s", w.Code, w.Body.String())
	}
	raw, err := os.ReadFile(capture)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := mailmessage.ParseOriginal(raw)
	if err != nil {
		t.Fatal(err)
	}
	if parsed.Headers.Get("To") != "b@example.com" || parsed.Headers.Get("Subject") != "form" || parsed.Plain != "hello form" {
		t.Fatalf("message=%+v", parsed)
	}
}

func TestSendForwardCarriesOriginalMIMEThenNewAttachments(t *testing.T) {
	s, _ := testServer(t, ModeNormal)
	capture, _ := setTransport(t, s, "gmail", 0)
	s.startDetached = func([]string) (int, error) { return 0, nil }
	originalPath := filepath.Join(t.TempDir(), "original.eml")
	original := "From: Old <old@example.com>\r\nTo: You <you@example.com>\r\nDate: Tue, 2 Jan 2024 03:04:05 +0000\r\nSubject: Old subject\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=x\r\n\r\n--x\r\nContent-Type: multipart/related; boundary=r\r\n\r\n--r\r\nContent-Type: text/html\r\n\r\n<html><b>ORIGINAL HTML</b><img src=\"cid:image\"></html>\r\n--r\r\nContent-Type: image/png\r\nContent-ID: <image>\r\nContent-Transfer-Encoding: base64\r\n\r\nSU1H\r\n--r--\r\n--x\r\nContent-Type: application/pdf\r\nContent-Disposition: attachment; filename=old.pdf\r\nContent-Transfer-Encoding: base64\r\n\r\nT0xE\r\n--x--\r\n"
	if err := os.WriteFile(originalPath, []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	installNotmuchScript(t, s, fmt.Sprintf(`
if [ "$1" = search ] && echo "$*" | grep -q -- '--output=files'; then printf '[%s]\n' %q; exit 0; fi
exit 9
`, "%s", fmt.Sprintf("%q", originalPath)))
	body, contentType := multipartRequest(t, map[string]string{"account": "gmail", "to": "new@example.com", "subject": "Fwd", "body": "note", "forward_of": "orig"}, []struct {
		name, contentType string
		data              []byte
	}{{"new.bin", "application/octet-stream", []byte("NEW")}})
	w := request(t, s.Handler(), http.MethodPost, "/api/send", body, map[string]string{"Content-Type": contentType})
	if w.Code != 200 {
		t.Fatalf("forward=%d %s", w.Code, w.Body.String())
	}
	raw, _ := os.ReadFile(capture)
	parsed, err := mailmessage.ParseOriginal(raw)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(parsed.Plain, "Forwarded message") || !strings.Contains(parsed.Plain, "Old subject") || !strings.Contains(parsed.HTML, "ORIGINAL HTML") || !strings.Contains(parsed.HTML, "note") {
		t.Fatalf("forward body=%+v", parsed)
	}
	if len(parsed.Related) != 1 || parsed.Related[0].ContentID != "<image>" || string(parsed.Related[0].Data) != "IMG" {
		t.Fatalf("related=%+v", parsed.Related)
	}
	if len(parsed.Attachments) != 2 || parsed.Attachments[0].Filename != "old.pdf" || string(parsed.Attachments[0].Data) != "OLD" || parsed.Attachments[1].Filename != "new.bin" {
		t.Fatalf("attachments=%+v", parsed.Attachments)
	}
}

func TestSendTransportFailureTimeoutAndShadow(t *testing.T) {
	t.Run("failure is 502 and does not sync", func(t *testing.T) {
		s, _ := testServer(t, ModeNormal)
		_, _ = setTransport(t, s, "gmail", 7)
		called := false
		s.startDetached = func([]string) (int, error) { called = true; return 0, nil }
		body, ct := multipartRequest(t, map[string]string{"account": "gmail", "to": "b@example.com"}, nil)
		w := request(t, s.Handler(), http.MethodPost, "/api/send", body, map[string]string{"Content-Type": ct})
		if w.Code != 502 || called {
			t.Fatalf("failure=%d %s sync=%v", w.Code, w.Body.String(), called)
		}
	})
	t.Run("timeout is 502", func(t *testing.T) {
		s, _ := testServer(t, ModeNormal)
		dir := t.TempDir()
		script := filepath.Join(dir, "slow")
		if err := os.WriteFile(script, []byte("#!/bin/sh\nsleep 5\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		s.Config.AccountByName("gmail").SendArgv = []string{script}
		s.sendTimeout = 60 * time.Millisecond
		body, ct := multipartRequest(t, map[string]string{"account": "gmail", "to": "b@example.com"}, nil)
		started := time.Now()
		w := request(t, s.Handler(), http.MethodPost, "/api/send", body, map[string]string{"Content-Type": ct})
		if w.Code != 502 || !strings.Contains(w.Body.String(), "timed out") || time.Since(started) > time.Second {
			t.Fatalf("timeout=%d %s elapsed=%v", w.Code, w.Body.String(), time.Since(started))
		}
	})
	t.Run("shadow blocks", func(t *testing.T) {
		s, _ := testServer(t, ModeShadowReadonly)
		for _, tc := range []struct{ method, path string }{{"POST", "/api/send"}, {"POST", "/api/draft"}, {"DELETE", "/api/draft/x"}} {
			w := request(t, s.Handler(), tc.method, tc.path, strings.NewReader("{}"), map[string]string{"Content-Type": "application/json"})
			if w.Code != 405 {
				t.Fatalf("%s %s => %d", tc.method, tc.path, w.Code)
			}
		}
	})
}

func TestMBSyncSendSavesExactBytesIndexesUnderLockThenSyncs(t *testing.T) {
	s, _ := testServer(t, ModeNormal)
	capture, _ := setTransport(t, s, "work", 0)
	logPath := filepath.Join(t.TempDir(), "notmuch.log")
	installNotmuchScript(t, s, fmt.Sprintf(`
printf '%%s\n' "$*" >> %q
if [ "$1" = new ]; then exit 0; fi
exit 9
`, logPath))
	sync := newFakeSync(t, s)
	sync.run = func([]string, int) (int, error) {
		lock, acquired, err := flock.TryExclusive(filepath.Join(s.Config.StateDir, "lock"))
		if err != nil || !acquired {
			return -1, fmt.Errorf("sync before unlock")
		}
		_ = lock.Close()
		return 0, nil
	}
	body, ct := multipartRequest(t, map[string]string{"account": "work", "to": "b@example.com", "body": "sent"}, nil)
	w := request(t, s.Handler(), http.MethodPost, "/api/send", body, map[string]string{"Content-Type": ct})
	if w.Code != 200 {
		t.Fatalf("send=%d %s", w.Code, w.Body.String())
	}
	files, _ := filepath.Glob(filepath.Join(s.Config.MailRoot, "account.work", "Sent", "cur", "*_api."+maildirHostname()+":2,S"))
	if len(files) != 1 {
		t.Fatalf("sent files=%v", files)
	}
	saved, _ := os.ReadFile(files[0])
	transmitted, _ := os.ReadFile(capture)
	if !bytes.Equal(saved, transmitted) {
		t.Fatal("saved Sent copy differs from transmitted bytes")
	}
	data, _ := os.ReadFile(logPath)
	if string(data) != "new\n" {
		t.Fatalf("notmuch log=%q", data)
	}
	sync.next(time.Second)
}

func TestWriteSentCopyUsesExclusiveCollisionSuffixes(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1234, 0)
	base := filepath.Join(dir, fmt.Sprintf("1234.%d_api.%s:2,S", os.Getpid(), maildirHostname()))
	if err := os.WriteFile(base, []byte("existing"), 0o644); err != nil {
		t.Fatal(err)
	}
	const writers = 16
	var wg sync.WaitGroup
	errs := make(chan error, writers)
	for i := 0; i < writers; i++ {
		i := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := writeSentCopy(dir, []byte(fmt.Sprintf("message-%d", i)), now)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	files, err := filepath.Glob(filepath.Join(dir, fmt.Sprintf("1234.%d_api.%s*:2,S", os.Getpid(), maildirHostname())))
	if err != nil || len(files) != writers+1 {
		t.Fatalf("files=%v err=%v", files, err)
	}
	data, _ := os.ReadFile(base)
	if string(data) != "existing" {
		t.Fatalf("base collision overwritten: %q", data)
	}
}

func TestDraftSaveRejectsTrailingJSONWithoutMutation(t *testing.T) {
	for _, body := range []string{`{"account":"gmail"} {}`, `{"account":"gmail"} trailing`} {
		s, _ := testServer(t, ModeNormal)
		logPath := filepath.Join(t.TempDir(), "notmuch.log")
		installNotmuchScript(t, s, fmt.Sprintf("printf 'called\\n' >> %q\nexit 0\n", logPath))
		w := request(t, s.Handler(), http.MethodPost, "/api/draft", strings.NewReader(body), map[string]string{"Content-Type": "application/json"})
		if w.Code != 422 {
			t.Fatalf("body=%q status=%d response=%s", body, w.Code, w.Body.String())
		}
		if data, _ := os.ReadFile(logPath); len(data) != 0 {
			t.Fatalf("notmuch called for %q: %s", body, data)
		}
	}
}

func TestDraftSaveReplacementFoldersTagsThreadAndSafeDeletion(t *testing.T) {
	for _, accountName := range []string{"gmail", "work"} {
		t.Run(accountName, func(t *testing.T) {
			s, _ := testServer(t, ModeNormal)
			account := s.Config.AccountByName(accountName)
			account.DisplayName = "Draft Author"
			insideDir := filepath.Join(s.Config.MailRoot, account.PathSegment, "mail", "cur")
			insideName := "old:2,D"
			if account.Kind == "mbsync" {
				insideDir = filepath.Join(s.Config.MailRoot, account.PathSegment, "Drafts", "cur")
				insideName = "old:2,S"
			}
			if err := os.MkdirAll(insideDir, 0o755); err != nil {
				t.Fatal(err)
			}
			inside := filepath.Join(insideDir, insideName)
			unrelatedDir := filepath.Join(s.Config.MailRoot, account.PathSegment, "INBOX", "cur")
			if account.Kind == "lieer" {
				unrelatedDir = filepath.Join(s.Config.MailRoot, account.PathSegment, "mail", "cur")
			}
			if err := os.MkdirAll(unrelatedDir, 0o755); err != nil {
				t.Fatal(err)
			}
			unrelated := filepath.Join(unrelatedDir, "duplicate:2,S")
			outside := filepath.Join(t.TempDir(), "outside.eml")
			_ = os.WriteFile(inside, []byte("Message-ID: <old-id>\r\n\r\ndraft"), 0o644)
			_ = os.WriteFile(unrelated, []byte("Message-ID: <old-id>\r\n\r\nnot a draft"), 0o644)
			_ = os.WriteFile(outside, []byte("outside"), 0o644)
			inserted := filepath.Join(t.TempDir(), "inserted.eml")
			logPath := filepath.Join(t.TempDir(), "notmuch.log")
			filesJSON, _ := json.Marshal([]string{inside, unrelated, outside})
			installNotmuchScript(t, s, fmt.Sprintf(`
printf '%%s\n' "$*" >> %q
if [ "$1" = insert ]; then cat > %q; exit 0; fi
if [ "$1" = count ]; then printf '1\n'; exit 0; fi
if [ "$1" = search ] && echo "$*" | grep -q -- '--output=files'; then printf '%%s\n' %q; exit 0; fi
if [ "$1" = search ] && echo "$*" | grep -q -- '--output=threads'; then printf '["thread-1"]\n'; exit 0; fi
if [ "$1" = new ]; then exit 0; fi
exit 9
`, logPath, inserted, string(filesJSON)))
			payload := fmt.Sprintf(`{"account":%q,"to":" a@x, b@y ","cc":"c@z","bcc":"d@q","subject":"draft","body":"unfinished","in_reply_to":"reply-id","references":"<root>","replaces":"old-id"}`, accountName)
			w := request(t, s.Handler(), http.MethodPost, "/api/draft", strings.NewReader(payload), map[string]string{"Content-Type": "application/json"})
			if w.Code != 200 {
				t.Fatalf("draft=%d %s", w.Code, w.Body.String())
			}
			response := decodeMap(t, w)
			if response["thread"] != "thread-1" || response["id"] == "" {
				t.Fatalf("response=%v", response)
			}
			raw, _ := os.ReadFile(inserted)
			parsed, err := mailmessage.ParseOriginal(raw)
			if err != nil {
				t.Fatal(err)
			}
			if parsed.Headers.Get("From") != "Draft Author <"+account.Address()+">" || parsed.Headers.Get("To") != "a@x, b@y" || parsed.Headers.Get("In-Reply-To") != "<reply-id>" || parsed.Headers.Get("References") != "<root>" {
				t.Fatalf("headers=%v", parsed.Headers)
			}
			log, _ := os.ReadFile(logPath)
			folder := draftFolder(account)
			for _, want := range []string{"insert --folder=" + folder + " --create-folder +draft +" + account.Tag + " -new -unread", "new"} {
				if !strings.Contains(string(log), want) {
					t.Fatalf("missing %q in\n%s", want, log)
				}
			}
			if _, err := os.Stat(inside); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("inside draft remains: %v", err)
			}
			if _, err := os.Stat(unrelated); err != nil {
				t.Fatalf("unrelated duplicate was touched: %v", err)
			}
			if _, err := os.Stat(outside); err != nil {
				t.Fatalf("outside file was touched: %v", err)
			}
		})
	}
}

func TestDeleteDraftStatusSafetyLockAndFailures(t *testing.T) {
	t.Run("404 and 409", func(t *testing.T) {
		for _, tc := range []struct {
			counts string
			code   int
		}{{"0", 404}, {"1\n0", 409}} {
			s, _ := testServer(t, ModeNormal)
			counter := filepath.Join(t.TempDir(), "counter")
			if tc.code == 404 {
				installNotmuchScript(t, s, "if [ \"$1\" = count ]; then printf '0\\n'; exit 0; fi\nexit 9\n")
			} else {
				installNotmuchScript(t, s, fmt.Sprintf("if [ \"$1\" = count ]; then if [ ! -f %q ]; then touch %q; printf '1\\n'; else printf '0\\n'; fi; exit 0; fi\nexit 9\n", counter, counter))
			}
			w := request(t, s.Handler(), http.MethodDelete, "/api/draft/id", nil, nil)
			if w.Code != tc.code {
				t.Fatalf("want %d got %d %s", tc.code, w.Code, w.Body.String())
			}
		}
	})
	t.Run("URL-decodes message id", func(t *testing.T) {
		s, _ := testServer(t, ModeNormal)
		logPath := filepath.Join(t.TempDir(), "notmuch-args")
		installNotmuchScript(t, s, fmt.Sprintf("printf '%%s\\n' \"$@\" >> %q\nif [ \"$1\" = count ]; then printf '1\\n'; exit 0; fi\nif [ \"$1\" = search ]; then printf '[]\\n'; exit 0; fi\nexit 9\n", logPath))
		w := request(t, s.Handler(), http.MethodDelete, "/api/draft/a%40b.test", nil, nil)
		if w.Code != 200 {
			t.Fatalf("delete=%d %s", w.Code, w.Body.String())
		}
		logged, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(logged), `id:"a@b.test"`) || strings.Contains(string(logged), "%40") {
			t.Fatalf("message id was not URL-decoded: %s", logged)
		}
	})
	t.Run("removes only draft physical duplicate", func(t *testing.T) {
		s, _ := testServer(t, ModeNormal)
		mailDir := filepath.Join(s.Config.MailRoot, "account.gmail", "mail", "cur")
		if err := os.MkdirAll(mailDir, 0o755); err != nil {
			t.Fatal(err)
		}
		draft := filepath.Join(mailDir, "same:2,D")
		unrelated := filepath.Join(mailDir, "same-copy:2,S")
		_ = os.WriteFile(draft, []byte("Message-ID: <same>\r\n\r\ndraft"), 0o644)
		_ = os.WriteFile(unrelated, []byte("Message-ID: <same>\r\n\r\nreceived"), 0o644)
		filesJSON, _ := json.Marshal([]string{draft, unrelated})
		installNotmuchScript(t, s, fmt.Sprintf("if [ \"$1\" = count ]; then printf '1\\n'; exit 0; fi\nif [ \"$1\" = search ]; then printf '%%s\\n' %q; exit 0; fi\nif [ \"$1\" = new ]; then exit 0; fi\nexit 9\n", string(filesJSON)))
		w := request(t, s.Handler(), http.MethodDelete, "/api/draft/same", nil, nil)
		if w.Code != 200 {
			t.Fatalf("delete=%d %s", w.Code, w.Body.String())
		}
		if _, err := os.Stat(draft); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("draft remains: %v", err)
		}
		if _, err := os.Stat(unrelated); err != nil {
			t.Fatalf("unrelated duplicate removed: %v", err)
		}
	})
	t.Run("lock contention and notmuch failure", func(t *testing.T) {
		s, _ := testServer(t, ModeNormal)
		s.mutationTimeout = 70 * time.Millisecond
		s.lockPollInterval = 10 * time.Millisecond
		lock, acquired, err := flock.TryExclusive(filepath.Join(s.Config.StateDir, "lock"))
		if err != nil || !acquired {
			t.Fatal(err)
		}
		w := request(t, s.Handler(), http.MethodDelete, "/api/draft/id", nil, nil)
		_ = lock.Close()
		if w.Code != 503 {
			t.Fatalf("lock=%d %s", w.Code, w.Body.String())
		}
		installNotmuchScript(t, s, "printf 'broken\\n' >&2; exit 7\n")
		w = request(t, s.Handler(), http.MethodDelete, "/api/draft/id", nil, nil)
		if w.Code != 400 || !strings.Contains(w.Body.String(), "broken") {
			t.Fatalf("failure=%d %s", w.Code, w.Body.String())
		}
	})
}

func TestDeleteDraftRetryReindexesMissingStalePath(t *testing.T) {
	s, _ := testServer(t, ModeNormal)
	dir := filepath.Join(s.Config.MailRoot, "account.gmail", "mail", "cur")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	draft := filepath.Join(dir, "retry:2,D")
	if err := os.WriteFile(draft, []byte("Message-ID: <retry>\r\n\r\ndraft"), 0o644); err != nil {
		t.Fatal(err)
	}
	newCounter := filepath.Join(t.TempDir(), "new-count")
	files, _ := json.Marshal([]string{draft})
	installNotmuchScript(t, s, fmt.Sprintf(`
		if [ "$1" = count ]; then printf '1\n'; exit 0; fi
		if [ "$1" = search ]; then printf '%%s\n' %q; exit 0; fi
		if [ "$1" = new ]; then
		  n=0; [ ! -f %q ] || n=$(cat %q); n=$((n+1)); printf '%%s' "$n" > %q
		  [ "$n" -gt 1 ] && exit 0
		  printf 'index failed\n' >&2; exit 8
		fi
		exit 9
	`, string(files), newCounter, newCounter, newCounter))
	for attempt, wantCode := range []int{400, 200} {
		w := request(t, s.Handler(), http.MethodDelete, "/api/draft/retry", nil, nil)
		if w.Code != wantCode {
			t.Fatalf("attempt %d: %d %s", attempt+1, w.Code, w.Body.String())
		}
	}
	if _, err := os.Stat(draft); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("draft remains: %v", err)
	}
	if data, err := os.ReadFile(newCounter); err != nil || string(data) != "2" {
		t.Fatalf("notmuch new count=%q err=%v", data, err)
	}
}

func TestMBSyncSendWaitsForMutationLockAndReportsIndexFailure(t *testing.T) {
	// msmtp is a network call that touches no local state, so it must not hold
	// the lock a sync and every other mutation are waiting on.
	t.Run("transport runs outside the mutation lock", func(t *testing.T) {
		s, _ := testServer(t, ModeNormal)
		capture, _ := setTransport(t, s, "work", 0)
		installNotmuchScript(t, s, "if [ \"$1\" = new ]; then exit 0; fi\nexit 9\n")
		newFakeSync(t, s)
		s.mutationTimeout = 2 * time.Second
		s.lockPollInterval = 10 * time.Millisecond
		lock, acquired, err := flock.TryExclusive(filepath.Join(s.Config.StateDir, "lock"))
		if err != nil || !acquired {
			t.Fatal(err)
		}
		body, ct := multipartRequest(t, map[string]string{"account": "work", "to": "b@example.com"}, nil)
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			done <- request(t, s.Handler(), http.MethodPost, "/api/send", body, map[string]string{"Content-Type": ct})
		}()
		waitForPath(t, capture, time.Second)
		if files, _ := filepath.Glob(filepath.Join(s.Config.MailRoot, "account.work", "Sent", "cur", "*")); len(files) != 0 {
			t.Fatalf("Sent copy written while the lock was held: %v", files)
		}
		_ = lock.Close()
		if w := <-done; w.Code != 200 || strings.Contains(w.Body.String(), "warning") {
			t.Fatalf("send=%d %s", w.Code, w.Body.String())
		}
		if files, _ := filepath.Glob(filepath.Join(s.Config.MailRoot, "account.work", "Sent", "cur", "*")); len(files) != 1 {
			t.Fatalf("Sent copy missing after the lock freed: %v", files)
		}
	})
	// Once msmtp has accepted the message nothing local can un-deliver it, so a
	// lock that never frees is a warning on a successful send, not a failure.
	t.Run("lock timeout after delivery warns", func(t *testing.T) {
		s, _ := testServer(t, ModeNormal)
		capture, _ := setTransport(t, s, "work", 0)
		newFakeSync(t, s)
		s.mutationTimeout = 70 * time.Millisecond
		s.lockPollInterval = 10 * time.Millisecond
		lock, acquired, err := flock.TryExclusive(filepath.Join(s.Config.StateDir, "lock"))
		if err != nil || !acquired {
			t.Fatal(err)
		}
		defer lock.Close()
		body, ct := multipartRequest(t, map[string]string{"account": "work", "to": "b@example.com"}, nil)
		w := request(t, s.Handler(), http.MethodPost, "/api/send", body, map[string]string{"Content-Type": ct})
		if w.Code != 200 || !strings.Contains(w.Body.String(), "message was delivered") {
			t.Fatalf("send=%d %s", w.Code, w.Body.String())
		}
		if _, err := os.Stat(capture); err != nil {
			t.Fatalf("transport did not run: %v", err)
		}
	})
	t.Run("notmuch new failure is a generic post-delivery warning", func(t *testing.T) {
		s, _ := testServer(t, ModeNormal)
		_, _ = setTransport(t, s, "work", 0)
		installNotmuchScript(t, s, "printf 'index failed at /private/mail/index\\n' >&2; exit 8\n")
		called := false
		s.startDetached = func([]string) (int, error) { called = true; return 0, nil }
		var logs bytes.Buffer
		oldWriter := log.Writer()
		log.SetOutput(&logs)
		defer log.SetOutput(oldWriter)
		body, ct := multipartRequest(t, map[string]string{"account": "work", "to": "b@example.com"}, nil)
		w := request(t, s.Handler(), http.MethodPost, "/api/send", body, map[string]string{"Content-Type": ct})
		response := w.Body.String()
		if w.Code != 200 || !strings.Contains(response, `"ok":true`) || !strings.Contains(response, "message was delivered") || strings.Contains(response, "index failed") || strings.Contains(response, "/private/mail") || called {
			t.Fatalf("failure=%d %s sync=%v", w.Code, response, called)
		}
		if !strings.Contains(logs.String(), "index failed at /private/mail/index") {
			t.Fatalf("detailed index failure missing from server log: %q", logs.String())
		}
	})
	// The sync is debounced, so it starts long after the response. A send whose
	// sync cannot start is still a successful send: the message is delivered and
	// indexed, and the next run pushes it.
	t.Run("debounced sync start failure is logged, not returned", func(t *testing.T) {
		s, _ := testServer(t, ModeNormal)
		_, _ = setTransport(t, s, "gmail", 0)
		sync := newFakeSync(t, s)
		sync.run = func([]string, int) (int, error) {
			return -1, errors.New("fork /private/bin/mail-sync: denied")
		}
		var logs bytes.Buffer
		oldWriter := log.Writer()
		log.SetOutput(&logs)
		defer log.SetOutput(oldWriter)
		body, ct := multipartRequest(t, map[string]string{"account": "gmail", "to": "b@example.com"}, nil)
		w := request(t, s.Handler(), http.MethodPost, "/api/send", body, map[string]string{"Content-Type": ct})
		response := w.Body.String()
		if w.Code != 200 || !strings.Contains(response, `"ok":true`) || strings.Contains(response, "warning") {
			t.Fatalf("failure=%d %s", w.Code, response)
		}
		sync.next(time.Second)
		s.Close()
		if !strings.Contains(logs.String(), "fork /private/bin/mail-sync: denied") {
			t.Fatalf("detailed sync failure missing from server log: %q", logs.String())
		}
	})
}

func TestSaveDraftLockAndInsertFailuresDoNotReplace(t *testing.T) {
	t.Run("lock contention", func(t *testing.T) {
		s, _ := testServer(t, ModeNormal)
		logPath := filepath.Join(t.TempDir(), "notmuch.log")
		installNotmuchScript(t, s, fmt.Sprintf("printf 'called\\n' >> %q\nexit 0\n", logPath))
		s.mutationTimeout = 60 * time.Millisecond
		s.lockPollInterval = 10 * time.Millisecond
		lock, acquired, err := flock.TryExclusive(filepath.Join(s.Config.StateDir, "lock"))
		if err != nil || !acquired {
			t.Fatal(err)
		}
		w := request(t, s.Handler(), http.MethodPost, "/api/draft", strings.NewReader(`{"account":"gmail"}`), map[string]string{"Content-Type": "application/json"})
		_ = lock.Close()
		if w.Code != 503 {
			t.Fatalf("lock=%d %s", w.Code, w.Body.String())
		}
		if data, _ := os.ReadFile(logPath); len(data) != 0 {
			t.Fatalf("notmuch ran under lock: %s", data)
		}
	})
	t.Run("insert failure", func(t *testing.T) {
		s, _ := testServer(t, ModeNormal)
		insideDir := filepath.Join(s.Config.MailRoot, "account.gmail", "mail", "cur")
		if err := os.MkdirAll(insideDir, 0o755); err != nil {
			t.Fatal(err)
		}
		old := filepath.Join(insideDir, "old")
		if err := os.WriteFile(old, []byte("old"), 0o644); err != nil {
			t.Fatal(err)
		}
		installNotmuchScript(t, s, "if [ \"$1\" = insert ]; then printf 'insert failed\\n' >&2; exit 4; fi\nexit 9\n")
		w := request(t, s.Handler(), http.MethodPost, "/api/draft", strings.NewReader(`{"account":"gmail","replaces":"old"}`), map[string]string{"Content-Type": "application/json"})
		if w.Code != 400 || !strings.Contains(w.Body.String(), "insert failed") {
			t.Fatalf("failure=%d %s", w.Code, w.Body.String())
		}
		if _, err := os.Stat(old); err != nil {
			t.Fatalf("old draft removed after failed insert: %v", err)
		}
	})
}
