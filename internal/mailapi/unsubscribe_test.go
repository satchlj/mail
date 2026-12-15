package mailapi

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/textproto"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	mailmessage "github.com/satchlj/mail/internal/message"
)

func TestParseUnsubscribeTakesTheFirstOfEachKind(t *testing.T) {
	cases := []struct {
		name   string
		header textproto.MIMEHeader
		want   unsubscribeTargets
	}{
		{"one-click https with mailto", textproto.MIMEHeader{
			"List-Unsubscribe":      {"<mailto:leave@list.test?subject=bye>, <https://list.test/u?id=1>, <https://second.test/>"},
			"List-Unsubscribe-Post": {" List-Unsubscribe=One-Click "},
		}, unsubscribeTargets{https: "https://list.test/u?id=1", mailto: "mailto:leave@list.test?subject=bye", oneClick: true}},
		// One-click is only honoured with an https URI to POST to.
		{"one-click over http only", textproto.MIMEHeader{
			"List-Unsubscribe":      {"<http://list.test/u>"},
			"List-Unsubscribe-Post": {"List-Unsubscribe=One-Click"},
		}, unsubscribeTargets{http: "http://list.test/u"}},
		// Whitespace folded into a long URI is not part of it.
		{"folded inside a URI", textproto.MIMEHeader{
			"List-Unsubscribe": {"<https://list.test/unsubscribe?token=abc def>"},
		}, unsubscribeTargets{https: "https://list.test/unsubscribe?token=abcdef"}},
		{"garbage", textproto.MIMEHeader{
			"List-Unsubscribe": {"please reply STOP, <javascript:alert(1)>, <https://>"},
		}, unsubscribeTargets{}},
		{"absent", textproto.MIMEHeader{}, unsubscribeTargets{}},
	}
	for _, tc := range cases {
		if got := parseUnsubscribe(tc.header); got != tc.want {
			t.Errorf("%s: got %#v want %#v", tc.name, got, tc.want)
		}
	}
	if view := (unsubscribeTargets{http: "http://a.test/"}).view(); view == nil || *view.HTTP != "http://a.test/" || view.Mailto != nil || view.OneClick {
		t.Fatalf("http-only view = %#v", view)
	}
	// The link offered to the user prefers https over an earlier http URI.
	if view := (unsubscribeTargets{http: "http://a.test/", https: "https://a.test/"}).view(); *view.HTTP != "https://a.test/" {
		t.Fatalf("view link = %q", *view.HTTP)
	}
	if (unsubscribeTargets{}).view() != nil {
		t.Fatal("no targets should render as null")
	}
}

func writeMessageFile(t *testing.T, headers string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "message:2,S")
	if err := os.WriteFile(path, []byte(headers+"\n\nList-Unsubscribe: <https://body.test/not-a-header>\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestReadUnsubscribeReadsOnlyTheFirstExistingFilesHeader(t *testing.T) {
	path := writeMessageFile(t, "From: a@list.test\nList-Unsubscribe: <mailto:leave@list.test>,\n\t<https://list.test/u>\nList-Unsubscribe-Post: List-Unsubscribe=One-Click")
	got := readUnsubscribe([]string{filepath.Join(t.TempDir(), "gone"), path})
	if got != (unsubscribeTargets{https: "https://list.test/u", mailto: "mailto:leave@list.test", oneClick: true}) {
		t.Fatalf("targets = %#v", got)
	}
	// A line after the header block is body, even if it looks like a header.
	if got := readUnsubscribe([]string{writeMessageFile(t, "From: a@list.test")}); got != (unsubscribeTargets{}) {
		t.Fatalf("body was read as header: %#v", got)
	}
}

// unsubscribeFake makes notmuch show return one message stored at path.
func unsubscribeFake(t *testing.T, s *Server, path, tags string) {
	t.Helper()
	installNotmuchScript(t, s, `
if [ "$1" = count ]; then printf '1\n'; exit 0; fi
if [ "$1" = show ]; then
  printf '[[[{"id":"m1","timestamp":2,"filename":["`+path+`"],"tags":[`+tags+`],"headers":{"From":"List <news@list.test>","To":"a@example.com","Subject":"News"},"body":[{"id":1,"content-type":"text/plain","content":"hi"}]},[]]]]\n'
  exit 0
fi
if [ "$1" = search ]; then printf '[]\n'; exit 0; fi
exit 9
`)
}

func TestMessageAndThreadCarryUnsubscribe(t *testing.T) {
	s, _ := testServer(t, ModeNormal)
	h := s.Handler()
	// The stock fixture has no file, so the field is present and null.
	if msg := decodeMap(t, request(t, h, "GET", "/api/message/m1", nil, nil)); msg["unsubscribe"] != nil {
		t.Fatalf("unsubscribe = %v", msg["unsubscribe"])
	} else if _, present := msg["unsubscribe"]; !present {
		t.Fatal("unsubscribe field missing")
	}
	path := writeMessageFile(t, "List-Unsubscribe: <https://list.test/u>, <mailto:leave@list.test>\nList-Unsubscribe-Post: List-Unsubscribe=One-Click")
	unsubscribeFake(t, s, path, `"gmail"`)
	msg := decodeMap(t, request(t, h, "GET", "/api/message/m1", nil, nil))
	want := map[string]any{"one_click": true, "http": "https://list.test/u", "mailto": "mailto:leave@list.test"}
	got, _ := msg["unsubscribe"].(map[string]any)
	if len(got) != 3 || got["one_click"] != want["one_click"] || got["http"] != want["http"] || got["mailto"] != want["mailto"] {
		t.Fatalf("message unsubscribe = %v", msg["unsubscribe"])
	}
	thread := decodeMap(t, request(t, h, "GET", "/api/thread/abc", nil, nil))
	first := thread["messages"].([]any)[0].(map[string]any)
	if first["unsubscribe"].(map[string]any)["http"] != "https://list.test/u" {
		t.Fatalf("thread unsubscribe = %v", first["unsubscribe"])
	}
}

func TestUnsubscribeOneClickPostsTheRFC8058Body(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	status := http.StatusOK
	list := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.String()+" "+r.Header.Get("Content-Type")+" "+r.Header.Get("User-Agent")+" "+string(body))
		code := status
		mu.Unlock()
		w.WriteHeader(code)
	}))
	defer list.Close()

	s, _ := testServer(t, ModeNormal)
	path := writeMessageFile(t, "List-Unsubscribe: <mailto:leave@list.test>, <"+list.URL+"/u?id=7>\nList-Unsubscribe-Post: List-Unsubscribe=One-Click")
	unsubscribeFake(t, s, path, `"gmail"`)
	// The production client refuses loopback, so the test trusts its server
	// directly while keeping the production redirect rule.
	client := list.Client()
	client.CheckRedirect = checkUnsubscribeRedirect
	s.unsubscribeClient = client

	// A URL in the request is ignored: the server acts only on the message.
	w := request(t, s.Handler(), "POST", "/api/unsubscribe", strings.NewReader(`{"id":"m1","url":"https://evil.test/"}`), nil)
	if w.Code != 200 || decodeMap(t, w)["method"] != "one_click" {
		t.Fatalf("unsubscribe = %d %s", w.Code, w.Body.String())
	}
	mu.Lock()
	if len(seen) != 1 || seen[0] != "POST /u?id=7 application/x-www-form-urlencoded "+unsubscribeUserAgent+" List-Unsubscribe=One-Click" {
		t.Fatalf("list saw %q", seen)
	}
	status = http.StatusGone
	mu.Unlock()
	if w := request(t, s.Handler(), "POST", "/api/unsubscribe", strings.NewReader(`{"id":"m1"}`), nil); w.Code != 502 || !strings.Contains(w.Body.String(), "410") {
		t.Fatalf("failed unsubscribe = %d %s", w.Code, w.Body.String())
	}
}

func TestUnsubscribeMailtoSendsFromTheReceivingAccount(t *testing.T) {
	s, _ := testServer(t, ModeNormal)
	path := writeMessageFile(t, "List-Unsubscribe: <mailto:leave@list.test,other@list.test?subject=Remove%20me&body=please+remove>, <http://list.test/u>")
	unsubscribeFake(t, s, path, `"gmail","inbox"`)
	capture, _ := setTransport(t, s, "gmail", 0)
	sync := newFakeSync(t, s)

	w := request(t, s.Handler(), "POST", "/api/unsubscribe", strings.NewReader(`{"id":"m1"}`), nil)
	if w.Code != 200 || decodeMap(t, w)["method"] != "mailto" {
		t.Fatalf("unsubscribe = %d %s", w.Code, w.Body.String())
	}
	raw, _ := os.ReadFile(capture)
	parsed, err := mailmessage.ParseOriginal(raw)
	if err != nil {
		t.Fatal(err)
	}
	// One recipient only, the RFC 6068 "+" kept literal, From the account.
	if parsed.Headers.Get("To") != "leave@list.test" || parsed.Headers.Get("Subject") != "Remove me" ||
		parsed.Headers.Get("From") != "a@example.com" || parsed.Plain != "please+remove" {
		t.Fatalf("sent headers=%v body=%q", parsed.Headers, parsed.Plain)
	}
	if argv := sync.next(time.Second); argv[len(argv)-1] != "gmail" {
		t.Fatalf("sync argv = %v", argv)
	}

	// Without a subject the request still says what it is.
	if _, subject, _, err := parseMailto("mailto:leave@list.test"); err != nil || subject != "unsubscribe" {
		t.Fatalf("default subject = %q %v", subject, err)
	}
	if _, _, _, err := parseMailto("mailto:?subject=x"); err == nil {
		t.Fatal("mailto without a recipient was accepted")
	}
}

func TestUnsubscribeWithoutAnAutomaticMethodAsksForTheLink(t *testing.T) {
	s, _ := testServer(t, ModeNormal)
	path := writeMessageFile(t, "List-Unsubscribe: <https://list.test/u>")
	unsubscribeFake(t, s, path, `"gmail"`)
	w := request(t, s.Handler(), "POST", "/api/unsubscribe", strings.NewReader(`{"id":"m1"}`), nil)
	if w.Code != 400 || decodeMap(t, w)["detail"] != "no automatic unsubscribe; open the link" {
		t.Fatalf("unsubscribe = %d %s", w.Code, w.Body.String())
	}
	if w := request(t, s.Handler(), "POST", "/api/unsubscribe", strings.NewReader(`{}`), nil); w.Code != 422 {
		t.Fatalf("missing id = %d", w.Code)
	}
}

func TestUnsubscribeClientRefusesNonPublicAddresses(t *testing.T) {
	for address, public := range map[string]bool{
		"93.184.215.14": true, "2606:4700::1111": true,
		"127.0.0.1": false, "::1": false, "10.1.2.3": false, "172.16.0.1": false, "192.168.1.1": false,
		"169.254.169.254": false, "fe80::1": false, "0.0.0.0": false, "::": false, "224.0.0.1": false,
		"100.100.100.100": false, "100.64.0.1": false, "fd7a:115c:a1e0::1": false, "::ffff:127.0.0.1": false,
		"255.255.255.255": false, "64:ff9b::7f00:1": false,
	} {
		if got := publicAddress(netip.MustParseAddr(address)); got != public {
			t.Errorf("publicAddress(%s) = %v", address, got)
		}
	}

	// The check runs on the resolved address, so a name that resolves to
	// loopback is refused just like a literal one.
	listener := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("the guarded client reached a loopback server")
	}))
	defer listener.Close()
	_, port, _ := net.SplitHostPort(listener.Listener.Addr().String())
	for _, target := range []string{"https://127.0.0.1:" + port + "/", "https://localhost:" + port + "/"} {
		resp, err := newUnsubscribeClient().Post(target, "text/plain", nil)
		if err == nil {
			resp.Body.Close()
			t.Fatalf("%s was reached", target)
		}
		if !strings.Contains(err.Error(), "refusing to connect to non-public address") {
			t.Fatalf("%s: %v", target, err)
		}
	}

	https := func(raw string) *http.Request {
		req, _ := http.NewRequest("GET", raw, nil)
		return req
	}
	if err := checkUnsubscribeRedirect(https("https://a.test/"), make([]*http.Request, 3)); err != nil {
		t.Fatalf("third redirect refused: %v", err)
	}
	if err := checkUnsubscribeRedirect(https("https://a.test/"), make([]*http.Request, 4)); err == nil {
		t.Fatal("fourth redirect allowed")
	}
	if err := checkUnsubscribeRedirect(https("http://a.test/"), make([]*http.Request, 1)); err == nil {
		t.Fatal("redirect to http allowed")
	}
}
