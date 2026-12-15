package mailcli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const maxJSON = 64 << 20

type failure struct {
	Kind      string `json:"kind"`
	Message   string `json:"message"`
	Status    int    `json:"status,omitempty"`
	Ambiguous bool   `json:"ambiguous,omitempty"`
	code      int
}

func (e *failure) Error() string { return e.Message }
func fail(kind, message string, code int) error {
	return &failure{Kind: kind, Message: message, code: code}
}

type Config struct {
	URL         string `json:"url"`
	SSH         string `json:"ssh,omitempty"`
	Remote      string `json:"remote,omitempty"`
	TokenFile   string `json:"token_file,omitempty"`
	Timeout     string `json:"timeout,omitempty"`
	Issuer      string `json:"issuer,omitempty"`
	ClientID    string `json:"client_id,omitempty"`
	RedirectURI string `json:"redirect_uri,omitempty"`
}

func configPath() string {
	if s := os.Getenv("UNIFIED_MAIL_CONFIG"); s != "" {
		return s
	}
	d := os.Getenv("XDG_CONFIG_HOME")
	if d == "" {
		h, _ := os.UserHomeDir()
		d = filepath.Join(h, ".config")
	}
	return filepath.Join(d, "unified-mail", "config.json")
}
func loadConfig(path string) (Config, error) {
	c := Config{Remote: "127.0.0.1:8377", Timeout: "180s", ClientID: "mail-cli", RedirectURI: "http://127.0.0.1:8765/callback"}
	b, e := os.ReadFile(path)
	if errors.Is(e, os.ErrNotExist) {
		return c, nil
	}
	if e != nil {
		return c, e
	}
	if e = json.Unmarshal(b, &c); e != nil {
		return c, fail("config", "invalid config JSON: "+e.Error(), 2)
	}
	return c, nil
}

type client struct {
	base      *url.URL
	http      *http.Client
	token     string
	userAgent string
}

func newClient(raw, token string, timeout time.Duration) (*client, error) {
	u, e := url.Parse(raw)
	if e != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, fail("config", "URL must be an http(s) origin/base path without credentials, query or fragment", 2)
	}
	if token != "" && u.Scheme != "https" {
		h := u.Hostname()
		ip := net.ParseIP(h)
		if h != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return nil, fail("config", "bearer tokens require HTTPS or a loopback SSH tunnel", 2)
		}
	}
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = nil
	return &client{base: u, token: token, userAgent: "unified-mail-cli/1", http: &http.Client{Transport: t, Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}
func (c *client) request(ctx context.Context, method, path, ctype string, body io.Reader) (*http.Response, error) {
	// path is restricted to this API; never resolve external URLs with credentials.
	if !strings.HasPrefix(path, "/api/") || strings.ContainsAny(path, "\r\n") {
		return nil, fail("usage", "request path must start with /api/", 2)
	}
	u := *c.base
	parts := strings.SplitN(path, "?", 2)
	u.Path = strings.TrimRight(c.base.Path, "/") + parts[0]
	u.RawPath = ""
	// Preserve escaping of message IDs (including slash) through URL.Path.
	p, e := url.PathUnescape(u.Path)
	if e != nil {
		return nil, fail("usage", "invalid escaped request path", 2)
	}
	u.RawPath = u.Path
	u.Path = p
	if len(parts) == 2 {
		u.RawQuery = parts[1]
	}
	r, e := http.NewRequestWithContext(ctx, method, u.String(), body)
	if e != nil {
		return nil, e
	}
	if file, ok := body.(*os.File); ok {
		st, e := file.Stat()
		if e != nil {
			return nil, e
		}
		pos, e := file.Seek(0, io.SeekCurrent)
		if e != nil {
			return nil, e
		}
		r.ContentLength = st.Size() - pos
	}
	r.Header.Set("Accept", "application/json")
	r.Header.Set("User-Agent", c.userAgent)
	if ctype != "" {
		r.Header.Set("Content-Type", ctype)
	}
	if c.token != "" {
		r.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, e := c.http.Do(r)
	if e != nil {
		return nil, &failure{Kind: "transport", Message: "request failed: " + safeNetError(e), Ambiguous: method != "GET" && method != "HEAD", code: 3}
	}
	if resp.StatusCode >= 300 {
		defer resp.Body.Close()
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		if resp.StatusCode == 401 || resp.StatusCode == 403 || resp.StatusCode < 400 {
			return nil, &failure{Kind: "auth", Message: "API authentication rejected; run auth login or provide a valid bearer token (redirects are not followed)", Status: resp.StatusCode, code: 4}
		}
		message := http.StatusText(resp.StatusCode)
		var v struct {
			Detail json.RawMessage `json:"detail"`
		}
		if json.Unmarshal(b, &v) == nil && len(v.Detail) > 0 {
			var s string
			if json.Unmarshal(v.Detail, &s) == nil {
				message = s
			} else {
				message = string(v.Detail)
			}
		}
		return nil, &failure{Kind: "api", Message: message, Status: resp.StatusCode, Ambiguous: resp.StatusCode >= 500 && method != "GET" && method != "HEAD", code: 5}
	}
	return resp, nil
}

// Client is the CLI's API client, exported so other front ends (the MCP
// server) share its path handling, redirect refusal and error semantics.
// It never retries.
type Client struct{ c *client }

// Failure is the structured error every Client call returns. Ambiguous is
// set when a mutating request may or may not have taken effect.
type Failure = failure

// NewClient returns a Client for the API at baseURL (no bearer token).
func NewClient(baseURL string, timeout time.Duration, userAgent string) (*Client, error) {
	c, e := newClient(baseURL, "", timeout)
	if e != nil {
		return nil, e
	}
	if userAgent != "" {
		c.userAgent = userAgent
	}
	return &Client{c: c}, nil
}

// JSON sends data (if non-nil) as a JSON body and returns the validated JSON response.
func (c *Client) JSON(ctx context.Context, method, path string, data any) (json.RawMessage, error) {
	return c.c.json(ctx, method, path, data)
}

// Request sends a raw request; the caller must close the response body.
func (c *Client) Request(ctx context.Context, method, path, contentType string, body io.Reader) (*http.Response, error) {
	return c.c.request(ctx, method, path, contentType, body)
}

// IDPath escapes a message or thread ID for use as one path segment.
func IDPath(id string) string { return idPath(id) }

func safeNetError(e error) string {
	// net/http errors include the request URL (queries can contain private mail).
	var ue *url.Error
	if errors.As(e, &ue) {
		return ue.Err.Error()
	}
	return e.Error()
}
func (c *client) json(ctx context.Context, method, path string, data any) (json.RawMessage, error) {
	var body io.Reader
	ctype := ""
	if data != nil {
		b, e := json.Marshal(data)
		if e != nil {
			return nil, e
		}
		body = strings.NewReader(string(b))
		ctype = "application/json"
	}
	r, e := c.request(ctx, method, path, ctype, body)
	if e != nil {
		return nil, e
	}
	defer r.Body.Close()
	b, e := io.ReadAll(io.LimitReader(r.Body, maxJSON+1))
	if e != nil {
		return nil, &failure{Kind: "transport", Message: "response interrupted", Ambiguous: method != "GET", code: 3}
	}
	if len(b) > maxJSON {
		return nil, &failure{Kind: "protocol", Message: "JSON response exceeds 64 MiB; narrow the query", Ambiguous: method != "GET" && method != "HEAD", code: 5}
	}
	if !json.Valid(b) {
		return nil, &failure{Kind: "protocol", Message: "expected JSON from API; received a login page or non-JSON response", Ambiguous: method != "GET" && method != "HEAD", code: 5}
	}
	return json.RawMessage(b), nil
}

// A private, temporary SSH tunnel uses the laptop's existing SSH configuration.
// No remote programs or changes to the backend/authentication are required.
func tunnel(ctx context.Context, host, remote string) (string, func(), error) {
	if host == "" || strings.HasPrefix(host, "-") || strings.ContainsAny(host, "\r\n\x00") {
		return "", nil, fail("config", "invalid SSH destination", 2)
	}
	rh, rp, e := net.SplitHostPort(remote)
	if e != nil || (rh != "127.0.0.1" && rh != "localhost" && rh != "::1") {
		return "", nil, fail("config", "SSH remote must be a loopback host:port", 2)
	}
	n, e := strconv.Atoi(rp)
	if e != nil || n < 1 || n > 65535 {
		return "", nil, fail("config", "invalid remote port", 2)
	}
	l, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		return "", nil, e
	}
	addr := l.Addr().String()
	l.Close()
	tctx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(tctx, "ssh", "-N", "-T", "-o", "BatchMode=yes", "-o", "ExitOnForwardFailure=yes", "-o", "ConnectTimeout=10", "-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=2", "-L", addr+":"+net.JoinHostPort(rh, rp), host)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	if e = cmd.Start(); e != nil {
		cancel()
		return "", nil, fail("transport", "cannot start ssh: "+e.Error(), 3)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	cleanup := func() { cancel(); <-done }
	timer := time.NewTimer(12 * time.Second)
	defer timer.Stop()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			cleanup()
			return "", nil, fail("transport", "connection canceled", 3)
		case <-done:
			cancel()
			return "", nil, fail("transport", "SSH tunnel failed; check `ssh -o BatchMode=yes "+host+" true` and existing host-key/key authentication", 3)
		case <-timer.C:
			cleanup()
			return "", nil, fail("transport", "SSH tunnel startup timed out", 3)
		case <-tick.C:
			conn, e := net.DialTimeout("tcp", addr, 100*time.Millisecond)
			if e == nil {
				conn.Close()
				return "http://" + addr, cleanup, nil
			}
		}
	}
}

func readInput(name string, in io.Reader) ([]byte, error) {
	var r io.Reader = in
	var f *os.File
	if name != "-" {
		var e error
		f, e = os.Open(name)
		if e != nil {
			return nil, fail("file", e.Error(), 6)
		}
		defer f.Close()
		r = f
	}
	b, e := io.ReadAll(io.LimitReader(r, maxJSON+1))
	if e != nil {
		return nil, fail("file", e.Error(), 6)
	}
	if len(b) > maxJSON {
		return nil, fail("file", "input exceeds 64 MiB", 6)
	}
	return b, nil
}
func jsonInput(name string, in io.Reader) (json.RawMessage, error) {
	b, e := readInput(name, in)
	if e != nil {
		return nil, e
	}
	if !json.Valid(b) {
		return nil, fail("usage", "input must be valid JSON", 2)
	}
	return b, nil
}

func writeDownload(r io.Reader, name string, force bool, out io.Writer) error {
	if name == "-" {
		_, e := io.Copy(out, r)
		return e
	}
	dir := filepath.Dir(name)
	f, e := os.CreateTemp(dir, ".unified-mail-download-*")
	if e != nil {
		return fail("file", e.Error(), 6)
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if _, e = io.Copy(f, r); e != nil {
		return fail("transport", "download interrupted; destination unchanged", 3)
	}
	if e = f.Sync(); e != nil {
		return fail("file", e.Error(), 6)
	}
	if e = f.Close(); e != nil {
		return e
	}
	if force {
		e = os.Rename(f.Name(), name)
	} else {
		e = os.Link(f.Name(), name)
	}
	if e != nil {
		return fail("file", fmt.Sprintf("cannot save %s: %v (use --force to replace)", name, e), 6)
	}
	return nil
}
