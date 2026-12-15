// Package notmuch is a thin, JSON-oriented client for the notmuch CLI.
package notmuch

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/satchlj/mail/internal/execenv"
)

// Error reports a failed notmuch command.
type Error struct {
	Args   []string
	Stderr string
	Err    error
}

func (e *Error) Error() string {
	if e.Stderr != "" {
		return e.Stderr
	}
	return fmt.Sprintf("notmuch %s: %v", strings.Join(e.Args, " "), e.Err)
}
func (e *Error) Unwrap() error { return e.Err }

// IsMissingFile reports whether err is notmuch (or RawMessage) failing to open
// an indexed file that is no longer on disk. mbsync renames files behind
// notmuch's back — adding ,U=<uid> after uploading a Sent copy, or changing
// flags — so the index lags the maildir until the next notmuch new.
func IsMissingFile(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	var nmErr *Error
	return errors.As(err, &nmErr) && strings.Contains(nmErr.Stderr, "Error opening") &&
		strings.Contains(nmErr.Stderr, "No such file or directory")
}

// Client invokes one notmuch binary with an instance-specific environment.
type Client struct {
	Binary  string
	Env     []string
	Timeout time.Duration
	command func(context.Context, string, ...string) *exec.Cmd
}

// NewClient constructs a client. env should be a complete environment; nil uses
// the process environment. NOTMUCH_CONFIG is replaced with notmuchConfig.
func NewClient(notmuchConfig string, env []string) *Client {
	if env == nil {
		env = os.Environ()
	}
	return &Client{
		Binary:  "notmuch",
		Env:     setEnv(env, "NOTMUCH_CONFIG", notmuchConfig),
		Timeout: 60 * time.Second,
		command: exec.CommandContext,
	}
}

func setEnv(env []string, key, value string) []string {
	prefix := key + "="
	result := make([]string, 0, len(env)+1)
	for _, item := range env {
		if !strings.HasPrefix(item, prefix) {
			result = append(result, item)
		}
	}
	return append(result, prefix+value)
}

func (c *Client) run(ctx context.Context, input []byte, timeout time.Duration, args ...string) ([]byte, error) {
	if timeout <= 0 {
		timeout = c.Timeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	command := c.command
	if command == nil {
		command = exec.CommandContext
	}
	binary, err := execenv.LookPath(c.Binary, c.Env)
	if err != nil {
		return nil, &Error{Args: append([]string(nil), args...), Err: err}
	}
	cmd := command(ctx, binary, args...)
	cmd.Args[0] = c.Binary
	cmd.Env = c.Env
	if input != nil {
		cmd.Stdin = bytes.NewReader(input)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			err = context.DeadlineExceeded
		}
		return nil, &Error{Args: append([]string(nil), args...), Stderr: strings.TrimSpace(stderr.String()), Err: err}
	}
	return stdout.Bytes(), nil
}

func decode(data []byte, target any) error {
	if err := json.Unmarshal(data, target); err != nil {
		return fmt.Errorf("decode notmuch JSON: %w", err)
	}
	return nil
}

func quoteID(id string) (string, error) {
	if strings.Contains(id, `"`) {
		return "", fmt.Errorf("invalid message id: %q", id)
	}
	return `id:"` + id + `"`, nil
}

// QueryTerm returns an infix-query term, quoting only values whose bytes could
// otherwise be parsed as query syntax. Simple folder names retain their exact
// historical representation.
func QueryTerm(prefix, value string) string {
	if !strings.ContainsAny(value, " \\\t\r\n\f\v()[]{}\"") {
		return prefix + ":" + value
	}
	return prefix + `:"` + strings.ReplaceAll(value, `"`, `""`) + `"`
}

// excludeFlag renders exclusion explicitly so no query inherits the config
// default. search.exclude_tags (deleted;spam) hides a message from EVERY query
// that doesn't name the tag — including id:/thread: lookups — so a message a
// preset lists because it mentions tag:spam would then 404 on open and silently
// resolve to nothing on mutation. Exclusion is therefore opt-in: only the
// endpoints running user/preset queries ask for it, targeted lookups never do.
func excludeFlag(exclude bool) string {
	return "--exclude=" + strconv.FormatBool(exclude)
}

// Search returns the raw JSON search result because its shape depends on output.
func (c *Client) Search(ctx context.Context, query string, limit, offset int, output string, exclude bool) (json.RawMessage, error) {
	return c.SearchSorted(ctx, query, limit, offset, output, "newest-first", exclude)
}

// SearchSorted returns raw JSON using an explicit notmuch sort order.
func (c *Client) SearchSorted(ctx context.Context, query string, limit, offset int, output, sortOrder string, exclude bool) (json.RawMessage, error) {
	data, err := c.run(ctx, nil, 0, "search", "--format=json", "--output="+output,
		excludeFlag(exclude), "--limit="+strconv.Itoa(limit), "--offset="+strconv.Itoa(offset),
		"--sort="+sortOrder, "--", query)
	return json.RawMessage(data), err
}

// Address returns raw JSON rows from notmuch address with address deduplication.
func (c *Client) Address(ctx context.Context, output, query string) (json.RawMessage, error) {
	data, err := c.run(ctx, nil, 0, "address", "--format=json", "--deduplicate=address", "--output="+output, "--", query)
	return json.RawMessage(data), err
}

// Count counts matching messages for a targeted lookup, without exclusion.
func (c *Client) Count(ctx context.Context, query string) (int, error) {
	return c.CountOutput(ctx, query, "messages", false)
}

// CountOutput counts either matching messages or matching threads. Keeping the
// unit explicit prevents a thread-list badge from accidentally using the
// notmuch default (messages).
func (c *Client) CountOutput(ctx context.Context, query, output string, exclude bool) (int, error) {
	args := []string{"count", excludeFlag(exclude)}
	switch output {
	case "messages":
		// Preserve the historical argv for callers that count messages.
	case "threads":
		args = append(args, "--output=threads")
	default:
		return 0, fmt.Errorf("unsupported count output %q", output)
	}
	args = append(args, "--", query)
	data, err := c.run(ctx, nil, 0, args...)
	if err != nil {
		return 0, err
	}
	count, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		return 0, fmt.Errorf("parse notmuch count: %w", err)
	}
	return count, nil
}

func (c *Client) ShowThread(ctx context.Context, threadID string) (json.RawMessage, error) {
	if strings.Contains(threadID, `"`) {
		return nil, fmt.Errorf("invalid thread id: %q", threadID)
	}
	data, err := c.run(ctx, nil, 0, "show", "--format=json", "--include-html",
		excludeFlag(false), "--entire-thread=true", "--", `thread:"`+threadID+`"`)
	return json.RawMessage(data), err
}

func (c *Client) ShowMessage(ctx context.Context, messageID string, body bool) (json.RawMessage, error) {
	id, err := quoteID(messageID)
	if err != nil {
		return nil, err
	}
	args := []string{"show", "--format=json", "--include-html", excludeFlag(false)}
	if !body {
		args = append(args, "--body=false")
	}
	args = append(args, "--entire-thread=false", "--", id)
	data, err := c.run(ctx, nil, 0, args...)
	return json.RawMessage(data), err
}

func (c *Client) GetPart(ctx context.Context, messageID string, part int) ([]byte, error) {
	id, err := quoteID(messageID)
	if err != nil {
		return nil, err
	}
	return c.run(ctx, nil, 0, "show", excludeFlag(false), "--part="+strconv.Itoa(part), "--", id)
}

func (c *Client) MessageFiles(ctx context.Context, query string) ([]string, error) {
	data, err := c.run(ctx, nil, 0, "search", "--format=json", "--output=files", excludeFlag(false), "--", query)
	if err != nil {
		return nil, err
	}
	var files []string
	return files, decode(data, &files)
}

func (c *Client) RawMessage(ctx context.Context, messageID string) ([]byte, error) {
	id, err := quoteID(messageID)
	if err != nil {
		return nil, err
	}
	files, err := c.MessageFiles(ctx, id)
	if err != nil {
		return nil, err
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("no file for message %q", messageID)
	}
	data, err := os.ReadFile(files[0])
	if err != nil {
		return nil, fmt.Errorf("read message %q: %w", files[0], err)
	}
	return data, nil
}

func (c *Client) Tag(ctx context.Context, ids, add, remove []string) error {
	if len(ids) == 0 || len(add)+len(remove) == 0 {
		return nil
	}
	quoted := make([]string, len(ids))
	for i, id := range ids {
		var err error
		quoted[i], err = quoteID(id)
		if err != nil {
			return err
		}
	}
	return c.TagQuery(ctx, strings.Join(quoted, " or "), add, remove)
}

// TagQuery applies tag changes to every message matching an arbitrary query.
// notmuch tag has no --exclude flag and search.exclude_tags does not apply to
// it, so this reaches excluded messages like the other targeted calls do.
func (c *Client) TagQuery(ctx context.Context, query string, add, remove []string) error {
	if strings.TrimSpace(query) == "" || len(add)+len(remove) == 0 {
		return nil
	}
	args := []string{"tag"}
	for _, tag := range add {
		args = append(args, "+"+tag)
	}
	for _, tag := range remove {
		args = append(args, "-"+tag)
	}
	args = append(args, "--", query)
	_, err := c.run(ctx, nil, 0, args...)
	return err
}

func (c *Client) Insert(ctx context.Context, raw []byte, folder string, add, remove []string) error {
	args := []string{"insert", "--folder=" + folder, "--create-folder"}
	for _, tag := range add {
		args = append(args, "+"+tag)
	}
	for _, tag := range remove {
		args = append(args, "-"+tag)
	}
	_, err := c.run(ctx, raw, 0, args...)
	return err
}

// New reconciles the maildir into notmuch, with the Python client's 300s limit.
func (c *Client) New(ctx context.Context) error {
	_, err := c.run(ctx, nil, 300*time.Second, "new")
	return err
}

// ShowQuery returns notmuch's JSON tree for an arbitrary validated query.
// entireThread selects --entire-thread=true; body controls --body=false.
func (c *Client) ShowQuery(ctx context.Context, query string, entireThread, body bool) (json.RawMessage, error) {
	args := []string{"show", "--format=json", "--include-html", excludeFlag(false)}
	if !body {
		args = append(args, "--body=false")
	}
	args = append(args, fmt.Sprintf("--entire-thread=%t", entireThread), "--", query)
	data, err := c.run(ctx, nil, 0, args...)
	return json.RawMessage(data), err
}

// Revision returns the database count, UUID, and revision.
type Revision struct {
	Count    int    `json:"count"`
	UUID     string `json:"uuid"`
	Revision int    `json:"revision"`
}

func (c *Client) Revision(ctx context.Context) (Revision, error) {
	data, err := c.run(ctx, nil, 0, "count", "--lastmod", "--", "*")
	if err != nil {
		return Revision{}, err
	}
	parts := strings.Split(strings.TrimSpace(string(data)), "\t")
	if len(parts) != 3 {
		return Revision{}, fmt.Errorf("unexpected notmuch --lastmod output %q", strings.TrimSpace(string(data)))
	}
	count, err := strconv.Atoi(parts[0])
	if err != nil {
		return Revision{}, fmt.Errorf("parse notmuch count: %w", err)
	}
	revision, err := strconv.Atoi(parts[2])
	if err != nil {
		return Revision{}, fmt.Errorf("parse notmuch revision: %w", err)
	}
	return Revision{Count: count, UUID: parts[1], Revision: revision}, nil
}

func (c *Client) ChangedMessageIDs(ctx context.Context, sinceRevision, limit int) ([]string, error) {
	data, err := c.run(ctx, nil, 0, "search", "--format=json", "--output=messages",
		"--limit="+strconv.Itoa(limit), "--", fmt.Sprintf("lastmod:%d..", sinceRevision))
	if err != nil {
		return nil, err
	}
	var ids []string
	return ids, decode(data, &ids)
}
