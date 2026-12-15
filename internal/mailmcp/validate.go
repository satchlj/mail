package mailmcp

import (
	"errors"
	"fmt"
	"mime"
	"net/mail"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	maxRecipients   = 20
	maxSubjectChars = 998
	maxBodyBytes    = 1 << 20
	maxIDLen        = 998
)

// formatAddress renders one parsed address for the backend, which joins and
// later re-splits recipient lists on commas. A display name that would need
// a comma, quote or backslash is dropped (the address is kept unchanged).
func formatAddress(a *mail.Address) string {
	if a.Name == "" || strings.ContainsAny(a.Name, `,"\`) {
		return a.Address
	}
	return a.String()
}

// parseRecipients validates one header's worth of recipients: each entry
// must be exactly one RFC 5322 address (optionally with a display name).
func parseRecipients(field string, values []string) ([]string, error) {
	out := make([]string, 0, len(values))
	for _, v := range values {
		v = strings.TrimSpace(v)
		if v == "" {
			return nil, fmt.Errorf("%s: empty address", field)
		}
		if strings.ContainsAny(v, "\r\n") {
			return nil, fmt.Errorf("%s: address contains a line break", field)
		}
		a, err := mail.ParseAddress(v)
		if err != nil {
			return nil, fmt.Errorf("%s: %q is not a valid RFC 5322 address (one address per list entry)", field, v)
		}
		out = append(out, formatAddress(a))
	}
	return out, nil
}

type recipients struct {
	To, Cc, Bcc []string
}

func (r recipients) count() int { return len(r.To) + len(r.Cc) + len(r.Bcc) }

// validateRecipients parses all three lists; requireTo is set for sends.
func validateRecipients(to, cc, bcc []string, requireTo bool) (recipients, error) {
	var r recipients
	var err error
	if r.To, err = parseRecipients("to", to); err != nil {
		return r, err
	}
	if r.Cc, err = parseRecipients("cc", cc); err != nil {
		return r, err
	}
	if r.Bcc, err = parseRecipients("bcc", bcc); err != nil {
		return r, err
	}
	if requireTo && len(r.To) == 0 {
		return r, errors.New("at least one To recipient is required")
	}
	if r.count() > maxRecipients {
		return r, fmt.Errorf("too many recipients (%d); the limit is %d across to, cc and bcc", r.count(), maxRecipients)
	}
	return r, nil
}

// splitHeaderAddresses parses a stored To/Cc/Bcc header (from a draft).
func splitHeaderAddresses(field, value string) ([]string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, nil
	}
	list, err := mail.ParseAddressList(value)
	if err != nil {
		return nil, fmt.Errorf("draft %s header is not a valid address list", field)
	}
	out := make([]string, 0, len(list))
	for _, a := range list {
		out = append(out, formatAddress(a))
	}
	return out, nil
}

func validateSubject(s string) error {
	if strings.ContainsAny(s, "\r\n") {
		return errors.New("subject must be a single line")
	}
	if utf8.RuneCountInString(s) > maxSubjectChars {
		return fmt.Errorf("subject exceeds %d characters", maxSubjectChars)
	}
	return nil
}

func validateBody(s string) error {
	if len(s) > maxBodyBytes {
		return fmt.Errorf("body exceeds %d bytes", maxBodyBytes)
	}
	if !utf8.ValidString(s) {
		return errors.New("body must be valid UTF-8")
	}
	return nil
}

// cleanMessageID trims angle brackets and rejects IDs the backend cannot
// quote or that could smuggle control characters.
func cleanMessageID(field, id string) (string, error) {
	id = strings.Trim(strings.TrimSpace(id), "<>")
	if id == "" {
		return "", fmt.Errorf("%s is required", field)
	}
	if len(id) > maxIDLen {
		return "", fmt.Errorf("%s is too long", field)
	}
	for _, r := range id {
		if r == '"' || unicode.IsControl(r) {
			return "", fmt.Errorf("%s contains characters a Message-ID cannot have", field)
		}
	}
	return id, nil
}

// cleanThreadID accepts a notmuch thread ID, optionally prefixed "thread:".
func cleanThreadID(id string) (string, error) {
	id = strings.TrimPrefix(strings.TrimSpace(id), "thread:")
	if id == "" || len(id) > 64 || strings.Trim(id, "0123456789abcdef") != "" {
		return "", errors.New("thread_id must be a notmuch thread ID (lowercase hex, from search results)")
	}
	return id, nil
}

// replyReferences mirrors the backend's send path (mailapi replyReferences):
// In-Reply-To is the original's ID, and References is the original's
// References with that ID appended (or just the ID when it had none).
func replyReferences(originalID, originalReferences string) (inReplyTo, references string) {
	irt := "<" + originalID + ">"
	refs := strings.Join(strings.Fields(originalReferences), " ")
	if refs == "" {
		return irt, irt
	}
	return irt, refs + " " + irt
}

var wordDecoder = &mime.WordDecoder{}

func decodeHeader(v string) string {
	if d, err := wordDecoder.DecodeHeader(v); err == nil {
		return d
	}
	return v
}

func hasTag(tags []string, tag string) bool {
	for _, t := range tags {
		if t == tag {
			return true
		}
	}
	return false
}
