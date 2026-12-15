package mailapi

import (
	"bytes"
	"log"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buffer bytes.Buffer
	flags := log.Flags()
	log.SetOutput(&buffer)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(nil)
		log.SetFlags(flags)
	})
	return &buffer
}

var timingRecordRE = regexp.MustCompile(
	`^mail_request time=\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d{3}\+00:00 id=(\S+) method=(\S+) route=(\S+) status=(\d+) duration_ms=\d+\.\d complete=(True|False)$`)

func timingRecord(t *testing.T, logged string) []string {
	t.Helper()
	for _, line := range strings.Split(strings.TrimSpace(logged), "\n") {
		if match := timingRecordRE.FindStringSubmatch(line); match != nil {
			return match
		}
	}
	t.Fatalf("no mail_request record in %q", logged)
	return nil
}

func TestCompletedResponseIsTimedAndSensitiveFieldsAreOmitted(t *testing.T) {
	s, _ := testServer(t, ModeNormal)
	buffer := captureLog(t)
	w := request(t, s.Handler(), "GET", "/api/message/private-id?q=private-search", nil,
		map[string]string{"Authorization": "Bearer private-token"})
	if w.Code != 200 {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if w.Header().Get("X-Request-ID") == "" || !strings.HasPrefix(w.Header().Get("Server-Timing"), "app;dur=") {
		t.Fatalf("headers = %v", w.Header())
	}
	record := timingRecord(t, buffer.String())
	if record[1] != w.Header().Get("X-Request-ID") {
		t.Fatalf("logged id %q != header %q", record[1], w.Header().Get("X-Request-ID"))
	}
	if record[2] != "GET" || record[3] != "/api/message/{messageID}" || record[4] != "200" || record[5] != "True" {
		t.Fatalf("record = %q", record[0])
	}
	if strings.Contains(record[0], "private-") {
		t.Fatalf("record leaked request detail: %q", record[0])
	}
}

func TestPanicLogsIncompleteWithoutSwallowingTheFailure(t *testing.T) {
	s, _ := testServer(t, ModeNormal)
	router := s.Handler().(interface {
		http.Handler
		Handle(string, http.Handler)
	})
	router.Handle("/api/boom", http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("private exception detail")
	}))
	buffer := captureLog(t)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest("GET", "/api/boom", nil))
	if w.Code != 500 {
		t.Fatalf("status = %d", w.Code)
	}
	record := timingRecord(t, buffer.String())
	if record[4] != "500" || record[5] != "False" {
		t.Fatalf("record = %q", record[0])
	}
	if strings.Contains(record[0], "private exception") {
		t.Fatalf("record leaked the panic value: %q", record[0])
	}
}

func TestUnroutedAPIRequestsUseThePythonPlaceholderAndOtherPathsAreNotLogged(t *testing.T) {
	s, _ := testServer(t, ModeNormal)
	handler := s.Handler()
	buffer := captureLog(t)
	if w := request(t, handler, "GET", "/api/nope", nil, nil); w.Code != 404 {
		t.Fatalf("status = %d", w.Code)
	}
	record := timingRecord(t, buffer.String())
	if record[3] != unmatchedRoute || record[4] != "404" || record[5] != "True" {
		t.Fatalf("record = %q", record[0])
	}
	buffer.Reset()
	request(t, handler, "GET", "/robots.txt", nil, nil)
	if strings.Contains(buffer.String(), "mail_request") {
		t.Fatalf("non-API request logged: %q", buffer.String())
	}
}

func TestRequestIDReusesTheChiValueAndStaysOneLogRecord(t *testing.T) {
	s, _ := testServer(t, ModeNormal)
	buffer := captureLog(t)
	w := request(t, s.Handler(), "GET", "/api/health", nil,
		map[string]string{"X-Request-Id": "inbound id\nmail_request forged"})
	if got := w.Header().Get("X-Request-ID"); got != "inbound_id_mail_request_forged" {
		t.Fatalf("request id = %q", got)
	}
	if lines := strings.Count(strings.TrimSpace(buffer.String()), "\n"); lines != 0 {
		t.Fatalf("expected a single record, got %q", buffer.String())
	}
	if record := timingRecord(t, buffer.String()); record[3] != "/api/health" {
		t.Fatalf("record = %q", record[0])
	}
}
