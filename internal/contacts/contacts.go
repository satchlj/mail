// Package contacts combines a native macOS Contacts helper with notmuch history.
package contacts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/satchlj/mail/internal/config"
)

const (
	savedTTL         = 300 * time.Second
	savedFailBackoff = 60 * time.Second
	historyTTL       = 900 * time.Second
	historyFailBack  = 60 * time.Second
	historyTimeout   = 60 * time.Second
)

var ErrPermission = errors.New("Contacts access not granted")
var emailRE = regexp.MustCompile(`^[^@\s]+@[^@\s]+\.[^@\s]+$`)

type AddressSource interface {
	Address(context.Context, string, string) (json.RawMessage, error)
}
type Contact struct {
	Name   string   `json:"name"`
	Emails []string `json:"emails"`
}
type History struct {
	Name   string `json:"name"`
	Email  string `json:"email"`
	Weight int    `json:"weight,omitempty"`
	order  int
}
type Suggestion struct {
	Name   string `json:"name"`
	Email  string `json:"email"`
	Source string `json:"source"`
}
type Status struct {
	Available    bool `json:"available"`
	Authorized   bool `json:"authorized"`
	SavedCount   int  `json:"saved_count"`
	HistoryCount int  `json:"history_count"`
}
type Suggestions struct {
	Contacts []Suggestion `json:"contacts"`
	History  []Suggestion `json:"history"`
}
type helperRequest struct {
	Operation string  `json:"operation"`
	Container *string `json:"container"`
	Name      string  `json:"name,omitempty"`
	Email     string  `json:"email,omitempty"`
}
type helperResponse struct {
	OK         bool      `json:"ok"`
	Available  bool      `json:"available"`
	Authorized bool      `json:"authorized"`
	Contacts   []Contact `json:"contacts"`
	Error      string    `json:"error"`
}

type HelperRunner func(context.Context, string, []byte) ([]byte, error)
type Service struct {
	Config        *config.Config
	Notmuch       AddressSource
	HelperPath    string
	Now           func() time.Time
	RunHelper     HelperRunner
	HelperTimeout time.Duration
	mu            sync.Mutex
	saved         []Contact
	savedNext     time.Time
	savedDone     chan struct{}
	history       []History
	historyNext   time.Time
	historyDone   chan struct{}
	available     bool
	authorized    bool
}

func New(cfg *config.Config, nm AddressSource, helper string) *Service {
	return &Service{Config: cfg, Notmuch: nm, HelperPath: helper, Now: time.Now, HelperTimeout: 40 * time.Second}
}
func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}
func productionHelper(ctx context.Context, path string, input []byte) ([]byte, error) {
	cmd := exec.CommandContext(ctx, path)
	cmd.Stdin = bytes.NewReader(input)
	var out, stderr bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("contacts helper: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	return out.Bytes(), nil
}
func (s *Service) callHelper(ctx context.Context, req helperRequest) (helperResponse, error) {
	if s.HelperPath == "" {
		return helperResponse{Available: false}, nil
	}
	if st, err := os.Stat(s.HelperPath); err != nil || st.IsDir() || st.Mode()&0111 == 0 {
		return helperResponse{Available: false}, nil
	}
	b, _ := json.Marshal(req)
	timeout := s.HelperTimeout
	if timeout <= 0 {
		timeout = 40 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	run := s.RunHelper
	if run == nil {
		run = productionHelper
	}
	out, err := run(ctx, s.HelperPath, b)
	if err != nil {
		return helperResponse{Available: false}, err
	}
	var r helperResponse
	if json.Unmarshal(out, &r) != nil {
		return helperResponse{Available: false}, errors.New("invalid contacts helper response")
	}
	return r, nil
}
func (s *Service) applyHelperCapabilityLocked(r helperResponse) bool {
	s.available = r.Available
	s.authorized = r.Authorized
	if r.Available && r.Authorized {
		return true
	}
	// Any structured capability denial invalidates native-contact data
	// immediately; retaining it could expose contacts after access is revoked.
	s.saved = nil
	return false
}
func (s *Service) fetchSaved(ctx context.Context) (helperResponse, bool, error) {
	r, err := s.callHelper(ctx, helperRequest{Operation: "list", Container: s.Config.ContactsContainer})
	if err != nil {
		return helperResponse{}, false, err
	}
	if r.Available && r.Authorized && r.OK {
		for i := range r.Contacts {
			emails := r.Contacts[i].Emails[:0]
			for _, e := range r.Contacts[i].Emails {
				if e = strings.ToLower(e); e != "" {
					emails = append(emails, e)
				}
			}
			r.Contacts[i].Emails = emails
		}
	}
	return r, true, nil
}

type addressRow struct {
	Name    string `json:"name"`
	Address string `json:"address"`
	Count   any    `json:"count"`
}

func count(v any) int {
	switch x := v.(type) {
	case float64:
		if x != 0 {
			return int(x)
		}
	case string:
		var n int
		if _, e := fmt.Sscan(x, &n); e == nil && n != 0 {
			return n
		}
	}
	return 1
}
func (s *Service) fetchHistory(ctx context.Context) ([]History, error) {
	if s.Notmuch == nil {
		return []History{}, nil
	}
	sendRaw, err := s.Notmuch.Address(ctx, "count", "not tag:spam and not tag:deleted and not tag:sent")
	if err != nil {
		return nil, err
	}
	var send []addressRow
	if json.Unmarshal(sendRaw, &send) != nil {
		return nil, errors.New("invalid notmuch sender JSON")
	}
	recRaw, err := s.Notmuch.Address(ctx, "recipients", "tag:sent")
	if err != nil {
		return nil, err
	}
	var rec []addressRow
	if json.Unmarshal(recRaw, &rec) != nil {
		return nil, errors.New("invalid notmuch recipient JSON")
	}
	own := map[string]bool{}
	for _, e := range s.Config.OwnAddresses {
		own[strings.ToLower(e)] = true
	}
	by := map[string]*History{}
	order := 0
	for _, r := range send {
		a := strings.ToLower(r.Address)
		if a == "" || own[a] {
			continue
		}
		h := by[a]
		if h == nil {
			h = &History{Email: a, Name: r.Name, order: order}
			order++
			by[a] = h
		}
		h.Weight += count(r.Count)
		if h.Name == "" && r.Name != "" {
			h.Name = r.Name
		}
	}
	for _, r := range rec {
		a := strings.ToLower(r.Address)
		if a == "" || own[a] {
			continue
		}
		h := by[a]
		if h == nil {
			h = &History{Email: a, Name: r.Name, order: order}
			order++
			by[a] = h
		}
		h.Weight += 25
		if r.Name != "" {
			h.Name = r.Name
		}
	}
	out := make([]History, 0, len(by))
	for _, h := range by {
		out = append(out, *h)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Weight == out[j].Weight {
			return out[i].order < out[j].order
		}
		return out[i].Weight > out[j].Weight
	})
	return out, nil
}
func (s *Service) refreshSaved(ctx context.Context) {
	s.mu.Lock()
	now := s.now()
	if !s.savedNext.IsZero() && !now.After(s.savedNext) {
		s.mu.Unlock()
		return
	}
	ch := s.savedDone
	if ch == nil {
		ch = make(chan struct{})
		s.savedDone = ch
		go func() {
			// Run on a detached context so a single aborted keystroke cannot
			// cancel the shared helper refresh for other callers.
			r, ok, err := s.fetchSaved(context.Background())

			s.mu.Lock()
			after := s.now()
			if err != nil || !ok {
				// Transient failure: preserve last valid cache and back off briefly.
				s.savedNext = after.Add(savedFailBackoff)
			} else if !s.applyHelperCapabilityLocked(r) {
				// Structured unavailability / unauthorized: cache for full TTL.
				s.savedNext = after.Add(savedTTL)
			} else if !r.OK {
				s.savedNext = after.Add(savedFailBackoff)
			} else {
				s.saved = r.Contacts
				s.savedNext = after.Add(savedTTL)
			}
			s.savedDone = nil
			close(ch)
			s.mu.Unlock()
		}()
	}
	s.mu.Unlock()
	select {
	case <-ch:
	case <-ctx.Done():
	}
}

func (s *Service) refreshHistory(ctx context.Context) {
	s.mu.Lock()
	now := s.now()
	if !s.historyNext.IsZero() && !now.After(s.historyNext) {
		s.mu.Unlock()
		return
	}
	ch := s.historyDone
	if ch == nil {
		ch = make(chan struct{})
		s.historyDone = ch
		go func() {
			fetchCtx, cancel := context.WithTimeout(context.Background(), historyTimeout)
			h, err := s.fetchHistory(fetchCtx)
			cancel()

			s.mu.Lock()
			after := s.now()
			if err == nil {
				s.history = h
				s.historyNext = after.Add(historyTTL)
			} else {
				// Retain last valid history and back off briefly so a failing
				// notmuch database is not hammered on every keystroke.
				s.historyNext = after.Add(historyFailBack)
			}
			s.historyDone = nil
			close(ch)
			s.mu.Unlock()
		}()
	}
	s.mu.Unlock()
	select {
	case <-ch:
	case <-ctx.Done():
	}
}

func (s *Service) refresh(ctx context.Context) {
	s.refreshSaved(ctx)
	s.refreshHistory(ctx)
}
func (s *Service) Status(ctx context.Context) Status {
	s.refresh(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	return Status{s.available, s.authorized, len(s.saved), len(s.history)}
}
func matches(q, name, email string) bool {
	q = strings.ToLower(strings.TrimSpace(q))
	hay := strings.ToLower(name + " " + email)
	for _, t := range strings.Fields(q) {
		if !strings.Contains(hay, t) {
			return false
		}
	}
	return true
}
func (s *Service) Suggest(ctx context.Context, q string, limit int) Suggestions {
	s.refresh(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	if limit < 0 {
		limit = 0
	}
	contacts := []Suggestion{}
	seen := map[string]bool{}
	for _, c := range s.saved {
		for _, e := range c.Emails {
			if matches(q, c.Name, e) {
				contacts = append(contacts, Suggestion{c.Name, e, "contact"})
				seen[e] = true
			}
		}
		if len(contacts) >= limit {
			break
		}
	}
	quota := limit - min(len(contacts), limit/2)
	history := []Suggestion{}
	for _, h := range s.history {
		if len(history) >= quota {
			break
		}
		if !seen[h.Email] && matches(q, h.Name, h.Email) {
			history = append(history, Suggestion{h.Name, h.Email, "history"})
		}
	}
	if len(contacts) > limit {
		contacts = contacts[:limit]
	}
	return Suggestions{contacts, history}
}
func (s *Service) IsSaved(ctx context.Context, email string) bool {
	s.refresh(ctx)
	s.mu.Lock()
	defer s.mu.Unlock()
	email = strings.ToLower(email)
	for _, c := range s.saved {
		for _, e := range c.Emails {
			if e == email {
				return true
			}
		}
	}
	return false
}
func (s *Service) Add(ctx context.Context, name, email string) error {
	s.refresh(ctx)
	s.mu.Lock()
	available, authorized := s.available, s.authorized
	s.mu.Unlock()
	if !available {
		return errors.New("Contacts framework unavailable")
	}
	if !authorized {
		return ErrPermission
	}
	email = strings.TrimSpace(email)
	if !emailRE.MatchString(email) {
		return fmt.Errorf("invalid email: %q", email)
	}
	r, err := s.callHelper(ctx, helperRequest{Operation: "add", Container: s.Config.ContactsContainer, Name: name, Email: email})
	if err != nil {
		return err
	}
	s.mu.Lock()
	capable := s.applyHelperCapabilityLocked(r)
	s.mu.Unlock()
	if !capable {
		if !r.Available {
			return errors.New("Contacts framework unavailable")
		}
		return ErrPermission
	}
	if !r.OK {
		if r.Error != "" {
			return errors.New(r.Error)
		}
		return errors.New("save failed")
	}
	s.mu.Lock()
	s.savedNext = time.Time{}
	s.mu.Unlock()
	return nil
}
