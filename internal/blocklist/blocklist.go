// Package blocklist implements the sender blocklist's pattern language, which
// the API (editing the list, applying it to existing mail) and mail-sync
// (screening newly indexed mail) must agree on exactly.
//
// A pattern is matched against the lowercased bare address of a message's From
// header. "*" matches any run of characters, including none; everything else is
// literal. Patterns are stored normalized, so matching never reinterprets one.
package blocklist

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/mail"
	"regexp"
	"strings"
	"unicode"

	"github.com/satchlj/mail/internal/notmuch"
)

// Normalize turns user input into a stored pattern:
//
//	bob@x.com          the exact address
//	@x.com, x.com      *@x.com, everyone at the domain but not its subdomains
//	*.x.com            *@*.x.com, the subdomains only
//	anything with * and @ is taken as it is
//
// It rejects empty input, embedded whitespace, and patterns with no literal
// text, such as "*" or "*@*", which would block every sender.
func Normalize(raw string) (string, error) {
	pattern := strings.ToLower(strings.TrimSpace(raw))
	if pattern == "" {
		return "", errors.New("blocked sender pattern is empty")
	}
	if strings.IndexFunc(pattern, unicode.IsSpace) >= 0 {
		return "", errors.New("blocked sender pattern contains whitespace")
	}
	for strings.Contains(pattern, "**") {
		pattern = strings.ReplaceAll(pattern, "**", "*")
	}
	// Only wildcards and separators means the pattern blocks (nearly) everyone,
	// which is never what a user meant.
	if strings.Trim(pattern, "*@.") == "" {
		return "", errors.New("blocked sender pattern would match every sender")
	}
	switch {
	case !strings.Contains(pattern, "@") && strings.HasPrefix(pattern, "*.") && !strings.Contains(pattern[2:], "*"):
		pattern = "*@" + pattern
	case !strings.Contains(pattern, "@") && !strings.Contains(pattern, "*"):
		pattern = "*@" + pattern
	case strings.HasPrefix(pattern, "@"):
		pattern = "*" + pattern
	}
	local, domain, ok := strings.Cut(pattern, "@")
	if !ok || local == "" || domain == "" || strings.Contains(domain, "@") {
		return "", errors.New("blocked sender pattern must be an address, a domain, or *.domain")
	}
	return pattern, nil
}

// Match reports whether address, already lowercased, matches pattern.
func Match(pattern, address string) bool {
	// Iterative glob match with single-star backtracking: on a mismatch the
	// most recent "*" absorbs one more character and matching resumes.
	p, a := 0, 0
	star, resume := -1, 0
	for a < len(address) {
		switch {
		case p < len(pattern) && pattern[p] == '*':
			star, resume = p, a
			p++
		case p < len(pattern) && pattern[p] == address[a]:
			p++
			a++
		case star >= 0:
			resume++
			p, a = star+1, resume
		default:
			return false
		}
	}
	for p < len(pattern) && pattern[p] == '*' {
		p++
	}
	return p == len(pattern)
}

// MatchAny reports whether address matches any of patterns.
func MatchAny(patterns []string, address string) bool {
	if address == "" {
		return false
	}
	for _, pattern := range patterns {
		if Match(pattern, address) {
			return true
		}
	}
	return false
}

var angleAddress = regexp.MustCompile(`<([^<>\s]+@[^<>\s]+)>`)

// Address returns the lowercased bare addr-spec of a From header value, or an
// empty string when it has none. Spam often carries headers net/mail rejects,
// so a malformed value falls back to its last angle-bracketed address.
func Address(from string) string {
	if list, err := mail.ParseAddressList(from); err == nil && len(list) > 0 {
		return strings.ToLower(list[0].Address)
	}
	if found := angleAddress.FindAllStringSubmatch(from, -1); len(found) > 0 {
		return strings.ToLower(found[len(found)-1][1])
	}
	bare := strings.TrimSpace(from)
	if strings.Count(bare, "@") == 1 && strings.IndexFunc(bare, unicode.IsSpace) < 0 {
		return strings.ToLower(bare)
	}
	return ""
}

// Prefilter returns a notmuch query that every message matching one of the
// patterns also matches, so a caller can narrow the index before the exact
// match in Go. It is empty when some pattern has no literal text notmuch can
// search for, and the caller must then scan without it.
func Prefilter(patterns []string) string {
	terms := make([]string, 0, len(patterns))
	for _, pattern := range patterns {
		literal := searchableLiteral(pattern)
		if literal == "" {
			return ""
		}
		terms = append(terms, `from:"`+strings.ReplaceAll(literal, `"`, `""`)+`"`)
	}
	if len(terms) == 0 {
		return ""
	}
	return "(" + strings.Join(terms, " or ") + ")"
}

// searchableLiteral picks the longest run of whole words in pattern. notmuch
// matches from: as a phrase of whole terms, so a word a "*" cuts into ("news*"
// matching "newsletter") is dropped rather than searched for as a word.
func searchableLiteral(pattern string) string {
	if !strings.Contains(pattern, "*") {
		return pattern
	}
	segments := strings.Split(pattern, "*")
	best := ""
	for i, segment := range segments {
		if i > 0 {
			segment = strings.TrimLeftFunc(segment, isWordRune)
		}
		if i < len(segments)-1 {
			segment = strings.TrimRightFunc(segment, isWordRune)
		}
		segment = strings.TrimFunc(segment, func(r rune) bool { return !isWordRune(r) })
		if len(segment) > len(best) {
			best = segment
		}
	}
	return best
}

func isWordRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

// MatchingMessages returns the ids of the messages matching query whose sender
// matches one of patterns. query is a targeted lookup, so it runs without
// notmuch's exclusions; callers say "not spam" themselves.
func MatchingMessages(ctx context.Context, nm *notmuch.Client, query string, patterns []string) ([]string, error) {
	if len(patterns) == 0 {
		return nil, nil
	}
	query = "(" + query + ")"
	if prefilter := Prefilter(patterns); prefilter != "" {
		query += " and " + prefilter
	}
	raw, err := nm.ShowQuery(ctx, query, false, false)
	if err != nil {
		return nil, err
	}
	senders, err := Senders(raw)
	if err != nil {
		return nil, fmt.Errorf("decode notmuch show JSON: %w", err)
	}
	var ids []string
	seen := make(map[string]bool, len(senders))
	for _, sender := range senders {
		if !seen[sender.ID] && MatchAny(patterns, Address(sender.From)) {
			seen[sender.ID] = true
			ids = append(ids, sender.ID)
		}
	}
	return ids, nil
}

// Sender is one message's id and From header.
type Sender struct {
	ID   string
	From string
}

// Senders extracts every message's id and From header from notmuch show JSON
// in any of its nestings, which is all the screener and the API need from it.
func Senders(raw []byte) ([]Sender, error) {
	var tree any
	if err := json.Unmarshal(raw, &tree); err != nil {
		return nil, err
	}
	var senders []Sender
	var walk func(any)
	walk = func(value any) {
		switch value := value.(type) {
		case []any:
			for _, item := range value {
				walk(item)
			}
		case map[string]any:
			id, _ := value["id"].(string)
			headers, _ := value["headers"].(map[string]any)
			if id != "" && headers != nil {
				from, _ := headers["From"].(string)
				senders = append(senders, Sender{ID: id, From: from})
			}
		}
	}
	walk(tree)
	return senders, nil
}
