// Package imapidle holds an IMAP IDLE connection open per mbsync account so
// new mail triggers a sync pass immediately instead of waiting for the next
// interval. It is a push hint and nothing more: it never changes mailbox state,
// never moves mail, and every failure degrades to the caller's periodic ticker.
//
// The client is deliberately minimal and maximally tolerant. Migadu's Dovecot
// sends unsolicited data (MODSEQ inside FETCH responses, among others) that has
// made stock isync abort with "malformed FETCH response"; here an untagged line
// that is not understood is simply not interesting, never an error.
package imapidle

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"time"
)

// AuthError marks a server-refused login. It is separate from every other
// failure because a wrong password must back off hard rather than retry
// quickly: Migadu locks an account that is hammered with bad credentials.
type AuthError struct{ Detail string }

func (e AuthError) Error() string { return "authentication refused: " + e.Detail }

const (
	// maxLine caps one accumulated response line. Lines can legitimately be very
	// long, so the cap is generous; beyond it the rest of the line is discarded
	// and the session continues rather than failing.
	maxLine = 256 * 1024
	// maxLiteral caps a literal the client skips over. Something larger than
	// this is not a response this client should be seeing at all.
	maxLiteral = 64 * 1024 * 1024
)

// Dialer opens a ready-to-use, already-encrypted connection to address. Tests
// inject one that reaches an in-process server with its own root CA.
type Dialer func(ctx context.Context, address string) (net.Conn, error)

// TLSDialer returns the production dialer: implicit TLS with TCP keepalive, so
// a connection that dies without a FIN is eventually noticed by the kernel as
// well as by the read deadline.
func TLSDialer(tlsConfig *tls.Config) Dialer {
	return func(ctx context.Context, address string) (net.Conn, error) {
		dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 60 * time.Second}
		conn, err := dialer.DialContext(ctx, "tcp", address)
		if err != nil {
			return nil, err
		}
		host, _, splitErr := net.SplitHostPort(address)
		settings := tlsConfig
		if settings == nil {
			settings = &tls.Config{MinVersion: tls.VersionTLS12}
		} else {
			settings = settings.Clone()
		}
		if settings.ServerName == "" && splitErr == nil {
			settings.ServerName = host
		}
		client := tls.Client(conn, settings)
		if err := client.HandshakeContext(ctx); err != nil {
			_ = conn.Close()
			return nil, err
		}
		return client, nil
	}
}

// client is one IMAP session. It is not safe for concurrent use; the watcher
// owns exactly one at a time.
type client struct {
	conn         net.Conn
	reader       *bufio.Reader
	tag          int
	capabilities map[string]bool
	postAuthCaps bool
}

func newClient(conn net.Conn) *client {
	return &client{conn: conn, reader: bufio.NewReader(conn), capabilities: map[string]bool{}}
}

func (c *client) Close() error { return c.conn.Close() }

// nextTag returns the tag for the next command.
func (c *client) nextTag() string {
	c.tag++
	return "a" + strconv.Itoa(c.tag)
}

// readLine returns one response line without its CRLF, skipping any literals it
// announces (including multi-literal responses such as ENVELOPE/BODY). Over-long
// lines are truncated rather than rejected.
func (c *client) readLine() (string, error) {
	line, err := c.readRawLine()
	if err != nil {
		return "", err
	}
	const maxLiteralsPerLine = 32
	for i := 0; i < maxLiteralsPerLine; i++ {
		// A line ending in {N} or {N+} continues with N raw bytes. Nothing this
		// client cares about lives inside a literal, so it is skipped to
		// resynchronize the stream.
		size, ok := literalSize(line)
		if !ok {
			return line, nil
		}
		if size > maxLiteral {
			return line, fmt.Errorf("literal of %d bytes is too large", size)
		}
		if _, err := io.CopyN(io.Discard, c.reader, int64(size)); err != nil {
			return line, err
		}
		// The remainder of the response follows the literal on the same logical line.
		rest, err := c.readRawLine()
		if err != nil {
			return line, err
		}
		line = line + " " + rest
	}
	return line, errors.New("too many literals on one IMAP line")
}

func (c *client) readRawLine() (string, error) {
	var out strings.Builder
	truncated := false
	for {
		// ReadSlice rather than ReadString so an enormous line is bounded here
		// instead of being accumulated in full.
		chunk, err := c.reader.ReadSlice('\n')
		if len(chunk) > 0 && !truncated {
			if out.Len()+len(chunk) > maxLine {
				truncated = true
			} else {
				out.Write(chunk)
			}
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if err != nil {
			return "", err
		}
		return strings.TrimRight(out.String(), "\r\n"), nil
	}
}

// literalSize reports the byte count a line's trailing {N} or {N+} announces.
func literalSize(line string) (int, bool) {
	if !strings.HasSuffix(line, "}") {
		return 0, false
	}
	open := strings.LastIndexByte(line, '{')
	if open < 0 {
		return 0, false
	}
	digits := strings.TrimSuffix(line[open+1:len(line)-1], "+")
	size, err := strconv.Atoi(digits)
	if err != nil || size < 0 {
		return 0, false
	}
	return size, true
}

func (c *client) write(text string) error {
	_, err := io.WriteString(c.conn, text)
	return err
}

// readGreeting consumes the server greeting and any capabilities it carries.
func (c *client) readGreeting() error {
	line, err := c.readLine()
	if err != nil {
		return fmt.Errorf("read greeting: %w", err)
	}
	c.noteCapabilities(line)
	upper := strings.ToUpper(line)
	switch {
	case strings.HasPrefix(upper, "* OK"), strings.HasPrefix(upper, "* PREAUTH"):
		return nil
	case strings.HasPrefix(upper, "* BYE"):
		return errors.New("server refused the connection")
	}
	return errors.New("unexpected greeting")
}

// noteCapabilities records capabilities from a CAPABILITY response or from a
// [CAPABILITY ...] response code on any other line.
func (c *client) noteCapabilities(line string) bool {
	upper := strings.ToUpper(line)
	body := ""
	if index := strings.Index(upper, "[CAPABILITY "); index >= 0 {
		body = upper[index+len("[CAPABILITY "):]
		if end := strings.IndexByte(body, ']'); end >= 0 {
			body = body[:end]
		}
	} else if strings.HasPrefix(upper, "* CAPABILITY ") {
		body = upper[len("* CAPABILITY "):]
	}
	if body == "" {
		return false
	}
	for _, capability := range strings.Fields(body) {
		c.capabilities[capability] = true
	}
	return true
}

// command sends one tagged command and consumes untagged lines until its
// completion, handing each untagged line to observe.
func (c *client) command(text string, observe func(string)) error {
	tag := c.nextTag()
	if err := c.write(tag + " " + text + "\r\n"); err != nil {
		return err
	}
	return c.awaitTagged(tag, observe)
}

// awaitTagged consumes lines until the tagged completion for tag.
func (c *client) awaitTagged(tag string, observe func(string)) error {
	for {
		line, err := c.readLine()
		if err != nil {
			return err
		}
		if c.noteCapabilities(line) {
			c.postAuthCaps = true
		}
		if !strings.HasPrefix(line, tag+" ") {
			if observe != nil {
				observe(line)
			}
			if isBye(line) {
				return errors.New("server sent BYE")
			}
			continue
		}
		rest := strings.TrimSpace(line[len(tag):])
		status, detail, _ := strings.Cut(rest, " ")
		switch strings.ToUpper(status) {
		case "OK":
			return nil
		case "NO":
			return &taggedError{status: "NO", detail: detail}
		default:
			return &taggedError{status: strings.ToUpper(status), detail: detail}
		}
	}
}

type taggedError struct{ status, detail string }

func (e *taggedError) Error() string {
	if e.detail == "" {
		return e.status
	}
	return e.status + " " + e.detail
}

// authenticate performs SASL PLAIN. LOGIN is deliberately not used: a password
// containing a quote, a backslash, or a space would need literal or quoted-
// string handling that this client has no reason to implement.
func (c *client) authenticate(user, password string) error {
	tag := c.nextTag()
	if err := c.write(tag + " AUTHENTICATE PLAIN\r\n"); err != nil {
		return err
	}
	// The server answers with a continuation before the initial response. Any
	// untagged chatter before it is ignored.
	for {
		line, err := c.readLine()
		if err != nil {
			return err
		}
		c.noteCapabilities(line)
		if strings.HasPrefix(line, "+") {
			break
		}
		if strings.HasPrefix(line, tag+" ") {
			return authFailure(line, tag)
		}
		if isBye(line) {
			return errors.New("server sent BYE")
		}
	}
	response := base64.StdEncoding.EncodeToString([]byte("\x00" + user + "\x00" + password))
	if err := c.write(response + "\r\n"); err != nil {
		return err
	}
	// Reset postAuthCaps right before reading the post-auth response so we know
	// whether the login response itself supplied post-auth capabilities.
	c.postAuthCaps = false
	if err := c.awaitTagged(tag, nil); err != nil {
		var tagged *taggedError
		if errors.As(err, &tagged) {
			return AuthError{Detail: tagged.status}
		}
		return err
	}
	return nil
}

// authFailure converts a tagged response arriving instead of a continuation.
func authFailure(line, tag string) error {
	rest := strings.TrimSpace(line[len(tag):])
	status, _, _ := strings.Cut(rest, " ")
	status = strings.ToUpper(status)
	if status == "NO" || status == "BAD" {
		// The detail is dropped: some servers echo the credential they rejected.
		return AuthError{Detail: status}
	}
	return fmt.Errorf("unexpected response to AUTHENTICATE: %s", status)
}

// hasCapability reports a capability, asking the server once post-auth if
// the capability wasn't already advertised and we haven't seen post-auth
// capabilities yet (many servers omit IDLE from pre-auth greetings).
func (c *client) hasCapability(name string) (bool, error) {
	upper := strings.ToUpper(name)
	if c.capabilities[upper] {
		return true, nil
	}
	if !c.postAuthCaps {
		c.postAuthCaps = true
		if err := c.command("CAPABILITY", nil); err != nil {
			return false, err
		}
	}
	return c.capabilities[upper], nil
}

// examine selects a mailbox read-only. The watcher must never change mailbox
// state, so SELECT is never used: EXAMINE cannot clear \Recent or expunge.
func (c *client) examine(mailbox string) error {
	return c.command("EXAMINE "+quoteMailbox(mailbox), nil)
}

// quoteMailbox renders a mailbox name as an IMAP quoted string.
func quoteMailbox(name string) string {
	replaced := strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(name)
	return `"` + replaced + `"`
}

// interesting reports whether an untagged line means the mailbox changed.
// Matching on keywords rather than parsing is the point: an unrecognized or
// malformed response can only ever cause a harmless extra sync pass.
func interesting(line string) bool {
	if !strings.HasPrefix(line, "*") {
		return false
	}
	upper := strings.ToUpper(line)
	for _, keyword := range [...]string{" EXISTS", " EXPUNGE", " RECENT", " FETCH"} {
		if strings.Contains(upper, keyword) {
			return true
		}
	}
	return false
}

func isBye(line string) bool {
	return strings.HasPrefix(strings.ToUpper(strings.TrimSpace(line)), "* BYE")
}
