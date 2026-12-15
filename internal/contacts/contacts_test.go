package contacts

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/satchlj/mail/internal/config"
)

type fakeAddresses struct {
	calls            int
	fail             bool
	send, recipients string
	outputs, queries []string
}

func (f *fakeAddresses) Address(_ context.Context, output, query string) (json.RawMessage, error) {
	f.calls++
	f.outputs = append(f.outputs, output)
	f.queries = append(f.queries, query)
	if f.fail {
		return nil, errors.New("notmuch failed")
	}
	if output == "count" {
		return json.RawMessage(f.send), nil
	}
	return json.RawMessage(f.recipients), nil
}
func contactsConfig(t *testing.T) *config.Config {
	d := t.TempDir()
	return &config.Config{StateDir: d, OwnAddresses: []string{"me@example.com"}}
}
func executable(t *testing.T) string {
	p := filepath.Join(t.TempDir(), "helper")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestHistoryRankingDedupMatchingAndCacheFailureRetention(t *testing.T) {
	cfg := contactsConfig(t)
	nm := &fakeAddresses{send: `[{"name":"Low","address":"low@example.com","count":2},{"name":"Old","address":"dup@example.com","count":5},{"name":"Me","address":"ME@example.com","count":99}]`, recipients: `[{"name":"Chosen","address":"DUP@example.com"},{"name":"Tie","address":"tie@example.com"}]`}
	now := time.Unix(1000, 0)
	s := New(cfg, nm, "")
	s.Now = func() time.Time { return now }
	got := s.Suggest(context.Background(), "chosen dup", 8)
	if len(got.History) != 1 || got.History[0].Name != "Chosen" || got.History[0].Email != "dup@example.com" {
		t.Fatalf("suggest=%#v", got)
	}
	all := s.Suggest(context.Background(), "", 8)
	if len(all.History) != 3 || all.History[0].Email != "dup@example.com" || all.History[0].Source != "history" {
		t.Fatalf("rank=%#v", all)
	}
	if nm.calls != 2 {
		t.Fatalf("calls=%d", nm.calls)
	}
	if strings.Join(nm.outputs, ",") != "count,recipients" || strings.Join(nm.queries, "|") != "not tag:spam and not tag:deleted and not tag:sent|tag:sent" {
		t.Fatalf("notmuch calls outputs=%v queries=%v", nm.outputs, nm.queries)
	}
	now = now.Add(901 * time.Second)
	nm.fail = true
	retained := s.Status(context.Background())
	if retained.HistoryCount != 3 {
		t.Fatalf("status=%#v", retained)
	}
	_ = s.Status(context.Background())
	if nm.calls != 3 {
		t.Fatalf("failed refresh should be cached, calls=%d", nm.calls)
	}
}

func TestHelperContainerNormalizationQuotaSavedAndAddInvalidation(t *testing.T) {
	container := "google-id"
	cfg := contactsConfig(t)
	cfg.ContactsContainer = &container
	nm := &fakeAddresses{send: `[{"name":"History","address":"history@example.com","count":9},{"name":"Duplicate","address":"saved@example.com","count":99}]`, recipients: `[]`}
	path := executable(t)
	now := time.Unix(2000, 0)
	listCalls := 0
	var requests []helperRequest
	s := New(cfg, nm, path)
	s.Now = func() time.Time { return now }
	s.RunHelper = func(_ context.Context, _ string, input []byte) ([]byte, error) {
		var req helperRequest
		if err := json.Unmarshal(input, &req); err != nil {
			return nil, err
		}
		requests = append(requests, req)
		if req.Operation == "add" {
			return []byte(`{"ok":true,"available":true,"authorized":true}`), nil
		}
		listCalls++
		return []byte(`{"ok":true,"available":true,"authorized":true,"contacts":[{"name":"Saved","emails":["SAVED@example.com","two@example.com"]}]}`), nil
	}
	status := s.Status(context.Background())
	if !status.Available || !status.Authorized || status.SavedCount != 1 || status.HistoryCount != 2 {
		t.Fatalf("status=%#v", status)
	}
	got := s.Suggest(context.Background(), "", 2)
	if len(got.Contacts) != 2 || len(got.History) != 1 || got.History[0].Email != "history@example.com" {
		t.Fatalf("quota/dedup=%#v", got)
	}
	if !s.IsSaved(context.Background(), "SAVED@EXAMPLE.COM") {
		t.Fatal("expected saved")
	}
	if err := s.Add(context.Background(), "Ada Lovelace", "ada@example.com"); err != nil {
		t.Fatal(err)
	}
	_ = s.Status(context.Background())
	if listCalls != 2 {
		t.Fatalf("add did not invalidate saved cache: %d", listCalls)
	}
	if requests[0].Container == nil || *requests[0].Container != container || requests[len(requests)-2].Operation != "add" {
		t.Fatalf("requests=%#v", requests)
	}
}

func TestUnavailablePermissionValidationMalformedAndTimeout(t *testing.T) {
	cfg := contactsConfig(t)
	s := New(cfg, &fakeAddresses{send: `[]`, recipients: `[]`}, "")
	if err := s.Add(context.Background(), "", "x@example.com"); err == nil || err.Error() != "Contacts framework unavailable" {
		t.Fatalf("unavailable=%v", err)
	}
	path := executable(t)
	s = New(cfg, &fakeAddresses{send: `[]`, recipients: `[]`}, path)
	s.RunHelper = func(context.Context, string, []byte) ([]byte, error) {
		return []byte(`{"ok":false,"available":true,"authorized":false}`), nil
	}
	if err := s.Add(context.Background(), "", "bad"); !errors.Is(err, ErrPermission) {
		t.Fatalf("permission precedence=%v", err)
	}
	s = New(cfg, &fakeAddresses{send: `[]`, recipients: `[]`}, path)
	s.RunHelper = func(_ context.Context, _ string, in []byte) ([]byte, error) {
		if strings.Contains(string(in), `"operation":"list"`) {
			return []byte(`{"ok":true,"available":true,"authorized":true,"contacts":[]}`), nil
		}
		return []byte(`{"ok":true,"available":true,"authorized":true}`), nil
	}
	if err := s.Add(context.Background(), "", "bad"); err == nil || !strings.Contains(err.Error(), "invalid email") {
		t.Fatalf("validation=%v", err)
	}
	s = New(cfg, &fakeAddresses{send: `[]`, recipients: `[]`}, path)
	s.RunHelper = func(context.Context, string, []byte) ([]byte, error) { return []byte(`not-json`), nil }
	if st := s.Status(context.Background()); st.Available || st.Authorized {
		t.Fatalf("malformed=%#v", st)
	}
}

func TestStructuredUnauthorizedAndUnavailableRemainDistinctAndClearCache(t *testing.T) {
	cfg := contactsConfig(t)
	path := executable(t)
	now := time.Unix(2500, 0)
	valid := `{"ok":true,"available":true,"authorized":true,"contacts":[{"name":"Saved","emails":["saved@example.com"]}]}`
	response := valid
	s := New(cfg, &fakeAddresses{send: `[]`, recipients: `[]`}, path)
	s.Now = func() time.Time { return now }
	s.RunHelper = func(context.Context, string, []byte) ([]byte, error) { return []byte(response), nil }
	if st := s.Status(context.Background()); st.SavedCount != 1 || !st.Available || !st.Authorized {
		t.Fatalf("initial=%#v", st)
	}
	now = now.Add(savedTTL + time.Nanosecond)
	response = `{"ok":false,"available":true,"authorized":false,"error":"Contacts access not granted"}`
	if st := s.Status(context.Background()); st.SavedCount != 0 || !st.Available || st.Authorized {
		t.Fatalf("unauthorized=%#v", st)
	}
	if s.IsSaved(context.Background(), "saved@example.com") {
		t.Fatal("unauthorized response retained saved contact")
	}

	now = now.Add(savedTTL + time.Nanosecond)
	response = valid
	if st := s.Status(context.Background()); st.SavedCount != 1 || !st.Available || !st.Authorized {
		t.Fatalf("repopulated=%#v", st)
	}
	now = now.Add(savedTTL + time.Nanosecond)
	response = `{"ok":false,"available":false,"authorized":false,"error":"framework unavailable"}`
	if st := s.Status(context.Background()); st.SavedCount != 0 || st.Available || st.Authorized {
		t.Fatalf("unavailable=%#v", st)
	}
}

func TestDefaultHelperTimeoutExceedsAuthorizationWait(t *testing.T) {
	s := New(contactsConfig(t), &fakeAddresses{send: `[]`, recipients: `[]`}, executable(t))
	if s.HelperTimeout <= 30*time.Second {
		t.Fatalf("helper timeout=%v", s.HelperTimeout)
	}
	s.RunHelper = func(ctx context.Context, _ string, _ []byte) ([]byte, error) {
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) <= 30*time.Second {
			t.Fatalf("helper deadline does not allow structured auth response: %v", deadline)
		}
		return []byte(`{"ok":false,"available":true,"authorized":false}`), nil
	}
	st := s.Status(context.Background())
	if !st.Available || st.Authorized {
		t.Fatalf("status=%#v", st)
	}
}

func TestSavedCacheTTLAndTransientFailureRetainsValidContacts(t *testing.T) {
	cfg := contactsConfig(t)
	path := executable(t)
	now := time.Unix(3000, 0)
	listCalls := 0
	fail := false
	malformed := false
	operationFailed := false
	s := New(cfg, &fakeAddresses{send: `[]`, recipients: `[]`}, path)
	s.Now = func() time.Time { return now }
	s.RunHelper = func(context.Context, string, []byte) ([]byte, error) {
		listCalls++
		if fail {
			return nil, errors.New("helper failed")
		}
		if malformed {
			return []byte(`not-json`), nil
		}
		if operationFailed {
			return []byte(`{"ok":false,"available":true,"authorized":true,"error":"temporary list failure"}`), nil
		}
		return []byte(`{"ok":true,"available":true,"authorized":true,"contacts":[{"name":"Saved","emails":["saved@example.com"]}]}`), nil
	}
	if st := s.Status(context.Background()); st.SavedCount != 1 || !st.Available || !st.Authorized {
		t.Fatalf("initial status=%#v", st)
	}
	now = now.Add(savedTTL)
	if !s.IsSaved(context.Background(), "saved@example.com") || listCalls != 1 {
		t.Fatalf("cache refreshed at exact TTL: calls=%d", listCalls)
	}
	now = now.Add(time.Nanosecond)
	fail = true
	if st := s.Status(context.Background()); st.SavedCount != 1 || !st.Available || !st.Authorized {
		t.Fatalf("transient failure discarded valid cache or status: %#v", st)
	}
	if listCalls != 2 {
		t.Fatalf("list calls=%d", listCalls)
	}

	now = now.Add(savedTTL + time.Nanosecond)
	fail = false
	malformed = true
	if st := s.Status(context.Background()); st.SavedCount != 1 || !st.Available || !st.Authorized {
		t.Fatalf("malformed response discarded valid cache or status: %#v", st)
	}
	if listCalls != 3 {
		t.Fatalf("list calls=%d", listCalls)
	}

	now = now.Add(savedTTL + time.Nanosecond)
	malformed = false
	operationFailed = true
	if st := s.Status(context.Background()); st.SavedCount != 1 || !st.Available || !st.Authorized {
		t.Fatalf("structured operation failure discarded valid cache or status: %#v", st)
	}
	if listCalls != 4 {
		t.Fatalf("list calls=%d", listCalls)
	}
}

func TestAddCapabilityDenialImmediatelyClearsSavedContacts(t *testing.T) {
	cfg := contactsConfig(t)
	path := executable(t)
	operation := "list"
	s := New(cfg, &fakeAddresses{send: `[]`, recipients: `[]`}, path)
	s.RunHelper = func(_ context.Context, _ string, input []byte) ([]byte, error) {
		var req helperRequest
		if err := json.Unmarshal(input, &req); err != nil {
			return nil, err
		}
		operation = req.Operation
		if req.Operation == "add" {
			return []byte(`{"ok":false,"available":true,"authorized":false,"error":"Contacts access not granted"}`), nil
		}
		return []byte(`{"ok":true,"available":true,"authorized":true,"contacts":[{"name":"Saved","emails":["saved@example.com"]}]}`), nil
	}
	if st := s.Status(context.Background()); st.SavedCount != 1 {
		t.Fatalf("initial status=%#v", st)
	}
	if err := s.Add(context.Background(), "Another", "another@example.com"); !errors.Is(err, ErrPermission) {
		t.Fatalf("add error=%v", err)
	}
	if operation != "add" {
		t.Fatalf("last operation=%q", operation)
	}
	if got := s.Suggest(context.Background(), "saved", 8); len(got.Contacts) != 0 {
		t.Fatalf("suggest exposed revoked contacts: %#v", got)
	}
	if s.IsSaved(context.Background(), "saved@example.com") {
		t.Fatal("IsSaved exposed revoked contact")
	}
	if st := s.Status(context.Background()); st.SavedCount != 0 || !st.Available || st.Authorized {
		t.Fatalf("revoked status=%#v", st)
	}
}
