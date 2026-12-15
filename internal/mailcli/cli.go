package mailcli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const help = `mail-cli [global options] COMMAND [command options] [arguments]

Agent-oriented CLI client for Mail. JSON stdout; JSON errors on stderr. Reads
do not mark mail read. No mutations are automatically retried.

Global: --url URL --ssh HOST --remote HOST:PORT --no-ssh --token-file FILE
        --config-file FILE --timeout 180s --pretty --jsonl --dry-run
Auth:   Configure url/issuer in ~/.config/unified-mail/config.json, then run 'auth login'.
SSH:    --ssh <mail-host> (forwards to loopback port 8377; override with --remote).

Commands:
  health | accounts | queries | revision
  search [--folder inbox --account unified] [--limit 50 --offset 0] [--all] QUERY
  inbox [--account unified] [--limit 50 --offset 0 --all]
  count [--output messages|threads] QUERY
  thread ID [--text] | message ID [--text]
  attachment ID PART --output FILE|- [--force]
  snippets THREAD_ID...
  changes --since REV | watch [--since REV --interval 10s]
  tag --id ID|--thread ID... [--add TAG... --remove TAG...]
  read|unread|flag|unflag|archive|unarchive|trash --id ID|--thread ID...
  send --account NAME --to ADDRESS... [--cc ... --bcc ... --subject TEXT]
       [--body TEXT|--body-file FILE|-] [--attach FILE...] [--reply-to ID|--forward ID]
  draft save (same compose flags, no attachments) [--replaces ID --references TEXT]
  draft delete ID
  contacts status | suggest [QUERY] [--limit 8] | is-saved EMAIL | add EMAIL [--name NAME]
  settings get | update --file FILE|-
  sync | push register --file FILE|-
  request METHOD /api/PATH [--data FILE|-] [--output FILE|- --force]
  auth login | status | logout
  configure [--url URL --ssh HOST --remote HOST:PORT --token-file FILE --timeout 180s]
  version | help

Repeated --id/--thread/--to/--attach flags; options may precede or follow operands.
--dry-run prints a request plan without connecting. Compose requires an explicit
account and recipients; body files keep message text out of shell history.
Exit codes: 0 success, 2 usage/config, 3 transport, 4 auth, 5 API/protocol, 6 file.
`

type stringsFlag []string

func (s *stringsFlag) String() string { return strings.Join(*s, ",") }
func (s *stringsFlag) Set(v string) error {
	if v == "" {
		return errors.New("empty value")
	}
	*s = append(*s, v)
	return nil
}

type options struct {
	Config
	configFile                string
	pretty, jsonl, dry, noSSH bool
	timeout                   time.Duration
}
type app struct {
	ctx      context.Context
	in       io.Reader
	out, err io.Writer
	opt      options
	c        *client
	close    func()
}

func Run(ctx context.Context, args []string, in io.Reader, out, stderr io.Writer, version string) int {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		fmt.Fprint(out, help)
		return 0
	}
	if args[0] == "version" {
		fmt.Fprintf(out, "{\"version\":%q}\n", version)
		return 0
	}
	path := configPath()
	for i, s := range args {
		if s == "--config-file" && i+1 < len(args) {
			path = args[i+1]
		}
		if strings.HasPrefix(s, "--config-file=") {
			path = strings.TrimPrefix(s, "--config-file=")
		}
	}
	c, e := loadConfig(path)
	if e != nil {
		return emitError(stderr, e)
	}
	if v := os.Getenv("UNIFIED_MAIL_URL"); v != "" {
		c.URL = v
		c.SSH = ""
	}
	if v := os.Getenv("UNIFIED_MAIL_SSH"); v != "" {
		c.SSH = v
	}
	if v := os.Getenv("UNIFIED_MAIL_TOKEN_FILE"); v != "" {
		c.TokenFile = v
	}
	o := options{Config: c, configFile: path}
	f := flag.NewFlagSet("unified-mail", flag.ContinueOnError)
	f.SetOutput(io.Discard)
	f.StringVar(&o.URL, "url", c.URL, "")
	f.StringVar(&o.SSH, "ssh", c.SSH, "")
	f.StringVar(&o.Remote, "remote", c.Remote, "")
	f.StringVar(&o.TokenFile, "token-file", c.TokenFile, "")
	f.StringVar(&o.Issuer, "issuer", c.Issuer, "")
	f.StringVar(&o.ClientID, "client-id", c.ClientID, "")
	f.StringVar(&o.RedirectURI, "redirect-uri", c.RedirectURI, "")
	f.StringVar(&o.configFile, "config-file", path, "")
	f.StringVar(&o.Timeout, "timeout", c.Timeout, "")
	f.BoolVar(&o.noSSH, "no-ssh", false, "")
	f.BoolVar(&o.pretty, "pretty", false, "")
	f.BoolVar(&o.jsonl, "jsonl", false, "")
	f.BoolVar(&o.dry, "dry-run", false, "")
	if e = f.Parse(args); e != nil {
		return emitError(stderr, fail("usage", e.Error(), 2))
	}
	if len(f.Args()) == 0 {
		return emitError(stderr, fail("usage", "missing command; run unified-mail help", 2))
	}
	// An explicit origin overrides a configured SSH transport unless --ssh is explicit.
	explicitURL, explicitSSH := false, false
	f.Visit(func(v *flag.Flag) {
		if v.Name == "url" {
			explicitURL = true
		}
		if v.Name == "ssh" {
			explicitSSH = true
		}
	})
	if o.noSSH || (explicitURL && !explicitSSH) {
		o.SSH = ""
	}
	o.timeout, e = time.ParseDuration(o.Timeout)
	if e != nil || o.timeout <= 0 {
		return emitError(stderr, fail("usage", "timeout must be a positive duration", 2))
	}
	a := &app{ctx: ctx, in: in, out: out, err: stderr, opt: o}
	defer func() {
		if a.close != nil {
			a.close()
		}
	}()
	e = a.execute(f.Args())
	if e != nil {
		return emitError(stderr, e)
	}
	return 0
}
func emitError(w io.Writer, e error) int {
	var f *failure
	if !errors.As(e, &f) {
		f = &failure{Kind: "internal", Message: e.Error(), code: 5}
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"error": f})
	return f.code
}
func (a *app) emit(v any) error {
	e := json.NewEncoder(a.out)
	if a.opt.pretty && !a.opt.jsonl {
		e.SetIndent("", "  ")
	}
	return e.Encode(v)
}

// flag's standard parser stops at operands. Move known flags and their values
// before operands, honoring -- so IDs/queries beginning with '-' are representable.
func parse(f *flag.FlagSet, args []string) error {
	f.SetOutput(io.Discard)
	var opts, rest []string
	for i := 0; i < len(args); i++ {
		s := args[i]
		if s == "--" {
			rest = append(rest, args[i+1:]...)
			break
		}
		if !strings.HasPrefix(s, "-") || s == "-" {
			rest = append(rest, s)
			continue
		}
		name := strings.TrimLeft(strings.SplitN(s, "=", 2)[0], "-")
		v := f.Lookup(name)
		if v == nil {
			return fail("usage", "unknown option "+s, 2)
		}
		opts = append(opts, s)
		b, ok := v.Value.(interface{ IsBoolFlag() bool })
		if (!ok || !b.IsBoolFlag()) && !strings.Contains(s, "=") {
			i++
			if i == len(args) {
				return fail("usage", "missing value for "+s, 2)
			}
			opts = append(opts, args[i])
		}
	}
	opts = append(opts, "--")
	opts = append(opts, rest...)
	if e := f.Parse(opts); e != nil {
		return fail("usage", e.Error(), 2)
	}
	return nil
}
func flags(name string) *flag.FlagSet { return flag.NewFlagSet(name, flag.ContinueOnError) }
func needArgs(args []string, n int) error {
	if len(args) != n {
		return fail("usage", fmt.Sprintf("expected %d argument(s), got %d", n, len(args)), 2)
	}
	return nil
}
func (a *app) connect() error {
	if a.c != nil {
		return nil
	}
	raw := a.opt.URL
	token := os.Getenv("UNIFIED_MAIL_TOKEN")
	if a.opt.SSH != "" {
		var e error
		raw, a.close, e = tunnel(a.ctx, a.opt.SSH, a.opt.Remote)
		if e != nil {
			return e
		}
		token = ""
	}
	if a.opt.SSH == "" && token == "" && a.opt.TokenFile != "" {
		b, e := os.ReadFile(a.opt.TokenFile)
		if e != nil {
			return fail("file", "cannot read token file", 6)
		}
		token = strings.TrimSpace(string(b))
	}
	if a.opt.SSH == "" && token == "" && !strings.HasPrefix(raw, "http://127.0.0.1:") && !strings.HasPrefix(raw, "http://localhost:") {
		var e error
		token, e = a.savedAccessToken()
		if e != nil {
			return e
		}
	}
	var e error
	a.c, e = newClient(raw, token, a.opt.timeout)
	return e
}
func (a *app) call(method, path string, data any) error {
	if a.opt.dry {
		return a.emit(map[string]any{"method": method, "path": path, "body": data})
	}
	if e := a.connect(); e != nil {
		return e
	}
	b, e := a.c.json(a.ctx, method, path, data)
	if e != nil {
		return e
	}
	return a.emit(b)
}
func (a *app) get(path string) (json.RawMessage, error) {
	if e := a.connect(); e != nil {
		return nil, e
	}
	return a.c.json(a.ctx, "GET", path, nil)
}
func query(path string, v url.Values) string { return path + "?" + v.Encode() }
func idPath(id string) string                { return url.PathEscape(strings.Trim(id, "<>")) }

func (a *app) execute(args []string) error {
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "help":
		fmt.Fprint(a.out, help)
		return nil
	case "health", "accounts", "queries", "revision", "sync":
		if e := needArgs(rest, 0); e != nil {
			return e
		}
		path := cmd
		if cmd == "accounts" {
			path = "config"
		}
		method := "GET"
		var data any
		if cmd == "sync" {
			method = "POST"
			data = map[string]any{}
		}
		return a.call(method, "/api/"+path, data)
	case "search", "inbox":
		return a.search(cmd, rest)
	case "count":
		f := flags(cmd)
		output := f.String("output", "messages", "")
		if e := parse(f, rest); e != nil {
			return e
		}
		if e := needArgs(f.Args(), 1); e != nil {
			return e
		}
		if *output != "messages" && *output != "threads" {
			return fail("usage", "output must be messages or threads", 2)
		}
		return a.call("GET", query("/api/count", url.Values{"q": {f.Arg(0)}, "output": {*output}}), nil)
	case "message", "thread":
		f := flags(cmd)
		text := f.Bool("text", false, "")
		if e := parse(f, rest); e != nil {
			return e
		}
		if e := needArgs(f.Args(), 1); e != nil {
			return e
		}
		p := "/api/" + cmd + "/" + idPath(f.Arg(0))
		if !*text || a.opt.dry {
			return a.call("GET", p, nil)
		}
		b, e := a.get(p)
		if e != nil {
			return e
		}
		var m struct {
			Body     string `json:"body_text"`
			Messages []struct {
				Body string `json:"body_text"`
			} `json:"messages"`
		}
		if e = json.Unmarshal(b, &m); e != nil {
			return e
		}
		if cmd == "message" {
			_, e = fmt.Fprintln(a.out, m.Body)
		} else {
			for _, v := range m.Messages {
				if _, e = fmt.Fprintln(a.out, v.Body); e != nil {
					break
				}
			}
		}
		return e
	case "snippets":
		if len(rest) == 0 {
			return fail("usage", "snippets requires thread IDs", 2)
		}
		return a.call("GET", query("/api/snippets", url.Values{"threads": {strings.Join(rest, ",")}}), nil)
	case "changes", "watch":
		return a.changes(cmd, rest)
	case "tag", "read", "unread", "flag", "unflag", "archive", "unarchive", "trash":
		return a.mutate(cmd, rest)
	case "send":
		return a.compose(false, rest)
	case "draft":
		if len(rest) == 0 {
			return fail("usage", "draft save|delete required", 2)
		}
		if rest[0] == "save" {
			return a.compose(true, rest[1:])
		}
		if rest[0] == "delete" {
			if e := needArgs(rest[1:], 1); e != nil {
				return e
			}
			return a.call("DELETE", "/api/draft/"+idPath(rest[1]), nil)
		}
		return fail("usage", "draft save|delete required", 2)
	case "attachment":
		return a.attachment(rest)
	case "contacts":
		return a.contacts(rest)
	case "settings", "push":
		if len(rest) == 0 || (cmd == "settings" && rest[0] == "get") {
			if cmd == "push" {
				return fail("usage", "push register --file FILE required", 2)
			}
			if len(rest) > 1 {
				return fail("usage", "unexpected arguments", 2)
			}
			return a.call("GET", "/api/settings", nil)
		}
		if (cmd == "settings" && rest[0] != "update") || (cmd == "push" && rest[0] != "register") {
			return fail("usage", "unknown subcommand", 2)
		}
		f := flags(cmd)
		file := f.String("file", "", "")
		if e := parse(f, rest[1:]); e != nil {
			return e
		}
		if e := needArgs(f.Args(), 0); e != nil {
			return e
		}
		if *file == "" {
			return fail("usage", "--file FILE|- required", 2)
		}
		b, e := jsonInput(*file, a.in)
		if e != nil {
			return e
		}
		path := "/api/settings"
		if cmd == "push" {
			path = "/api/push/devices"
		}
		return a.call("PUT", path, b)
	case "request":
		return a.raw(rest)
	case "configure":
		return a.configure(rest)
	case "auth":
		return a.auth(rest)
	default:
		return fail("usage", "unknown command "+cmd+"; run unified-mail help", 2)
	}
}

func (a *app) search(cmd string, args []string) error {
	f := flags(cmd)
	folder := f.String("folder", "", "")
	account := f.String("account", "unified", "")
	limit := f.Int("limit", 50, "")
	offset := f.Int("offset", 0, "")
	all := f.Bool("all", false, "")
	if e := parse(f, args); e != nil {
		return e
	}
	if *limit < 1 || *limit > 500 || *offset < 0 {
		return fail("usage", "limit must be 1..500 and offset nonnegative", 2)
	}
	if cmd == "inbox" {
		*folder = "inbox"
	}
	if len(f.Args()) > 1 {
		return fail("usage", "quote the notmuch query as one argument", 2)
	}
	q := f.Arg(0)
	if *folder != "" {
		if a.opt.dry {
			return a.emit(map[string]any{"method": "GET", "path": "/api/search", "folder": *folder, "account": *account, "query": q, "limit": *limit, "offset": *offset, "all": *all})
		}
		b, e := a.get("/api/queries")
		if e != nil {
			return e
		}
		var presets map[string]map[string]string
		if e = json.Unmarshal(b, &presets); e != nil {
			return e
		}
		p := presets[*account][*folder]
		if p == "" {
			return fail("usage", "unknown account/folder preset; run queries", 2)
		}
		if q != "" {
			q = "(" + p + ") and (" + q + ")"
		} else {
			q = p
		}
	}
	if q == "" {
		return fail("usage", "query or --folder required", 2)
	}
	if a.opt.dry {
		return a.call("GET", query("/api/search", url.Values{"q": {q}, "limit": {strconv.Itoa(*limit)}, "offset": {strconv.Itoa(*offset)}}), nil)
	}
	var collected []json.RawMessage = make([]json.RawMessage, 0)
	for {
		b, e := a.get(query("/api/search", url.Values{"q": {q}, "limit": {strconv.Itoa(*limit)}, "offset": {strconv.Itoa(*offset)}}))
		if e != nil {
			return e
		}
		var rows []json.RawMessage
		if e = json.Unmarshal(b, &rows); e != nil {
			return fail("protocol", "search response must be an array", 5)
		}
		if a.opt.jsonl {
			for _, r := range rows {
				if e = a.emit(r); e != nil {
					return e
				}
			}
		} else {
			collected = append(collected, rows...)
		}
		if !*all || len(rows) < *limit {
			break
		}
		*offset += len(rows)
	}
	if a.opt.jsonl {
		return nil
	}
	return a.emit(collected)
}
func (a *app) mutate(cmd string, args []string) error {
	f := flags(cmd)
	ids, threads, add, remove := stringsFlag{}, stringsFlag{}, stringsFlag{}, stringsFlag{}
	f.Var(&ids, "id", "")
	f.Var(&threads, "thread", "")
	f.Var(&add, "add", "")
	f.Var(&remove, "remove", "")
	if e := parse(f, args); e != nil {
		return e
	}
	if len(f.Args()) > 0 || len(ids)+len(threads) == 0 {
		return fail("usage", "at least one --id or --thread required; no positional targets", 2)
	}
	for _, t := range threads {
		if len(t) > 64 || t == "" || strings.Trim(t, "0123456789abcdef") != "" {
			return fail("usage", "thread IDs must be lowercase hexadecimal", 2)
		}
	}
	path := cmd
	switch cmd {
	case "read":
		remove = append(remove, "unread")
		path = "tag"
	case "unread":
		add = append(add, "unread")
		path = "tag"
	case "flag":
		add = append(add, "flagged")
		path = "tag"
	case "unflag":
		remove = append(remove, "flagged")
		path = "tag"
	}
	b := map[string]any{"ids": []string(ids), "threads": []string(threads)}
	if path == "tag" {
		if len(add)+len(remove) == 0 {
			return fail("usage", "tag requires --add or --remove", 2)
		}
		b["add"] = []string(add)
		b["remove"] = []string(remove)
	} else if len(add)+len(remove) > 0 {
		return fail("usage", "tag options apply only to tag/read/unread/flag/unflag", 2)
	}
	return a.call("POST", "/api/"+path, b)
}
func (a *app) contacts(args []string) error {
	if len(args) == 0 {
		return fail("usage", "contacts status|suggest|is-saved|add required", 2)
	}
	f := flags("contacts")
	name := f.String("name", "", "")
	limit := f.Int("limit", 8, "")
	if e := parse(f, args[1:]); e != nil {
		return e
	}
	switch args[0] {
	case "status":
		if e := needArgs(f.Args(), 0); e != nil {
			return e
		}
		return a.call("GET", "/api/contacts/status", nil)
	case "suggest":
		if len(f.Args()) > 1 || *limit < 1 || *limit > 25 {
			return fail("usage", "one query; limit must be 1..25", 2)
		}
		return a.call("GET", query("/api/contacts/suggest", url.Values{"q": {f.Arg(0)}, "limit": {strconv.Itoa(*limit)}}), nil)
	case "is-saved":
		if e := needArgs(f.Args(), 1); e != nil {
			return e
		}
		return a.call("GET", query("/api/contacts/is-saved", url.Values{"email": {f.Arg(0)}}), nil)
	case "add":
		if e := needArgs(f.Args(), 1); e != nil {
			return e
		}
		return a.call("POST", "/api/contacts", map[string]string{"name": *name, "email": f.Arg(0)})
	}
	return fail("usage", "unknown contacts command", 2)
}
func (a *app) changes(cmd string, args []string) error {
	f := flags(cmd)
	since := f.Int64("since", -1, "")
	interval := f.Duration("interval", 10*time.Second, "")
	if e := parse(f, args); e != nil {
		return e
	}
	if e := needArgs(f.Args(), 0); e != nil {
		return e
	}
	if *interval < time.Second {
		return fail("usage", "interval must be at least 1s", 2)
	}
	if *since < 0 {
		if cmd == "changes" {
			return fail("usage", "--since nonnegative revision required", 2)
		}
		if a.opt.dry {
			return a.emit(map[string]any{"watch": true, "from": "current revision", "interval": interval.String()})
		}
		b, e := a.get("/api/revision")
		if e != nil {
			return e
		}
		var v struct {
			Revision int64 `json:"revision"`
		}
		if e = json.Unmarshal(b, &v); e != nil {
			return e
		}
		*since = v.Revision
	}
	p := func() string { return query("/api/changes", url.Values{"since": {strconv.FormatInt(*since, 10)}}) }
	if cmd == "changes" || a.opt.dry {
		return a.call("GET", p(), nil)
	}
	a.opt.pretty = false
	a.opt.jsonl = true
	for {
		b, e := a.get(p())
		if e != nil {
			if a.ctx.Err() != nil {
				return nil
			}
			return e
		}
		var v struct {
			Revision int64 `json:"revision"`
		}
		if e = json.Unmarshal(b, &v); e != nil {
			return e
		}
		if v.Revision < *since {
			return fail("protocol", "database revision went backwards; restart watch after checking database identity", 5)
		}
		if e = a.emit(b); e != nil {
			return e
		}
		*since = v.Revision
		t := time.NewTimer(*interval)
		select {
		case <-a.ctx.Done():
			t.Stop()
			return nil
		case <-t.C:
		}
	}
}

func (a *app) configure(args []string) error {
	c := a.opt.Config
	f := flags("configure")
	f.StringVar(&c.URL, "url", c.URL, "")
	f.StringVar(&c.SSH, "ssh", c.SSH, "")
	f.StringVar(&c.Remote, "remote", c.Remote, "")
	f.StringVar(&c.TokenFile, "token-file", c.TokenFile, "")
	f.StringVar(&c.Issuer, "issuer", c.Issuer, "")
	f.StringVar(&c.ClientID, "client-id", c.ClientID, "")
	f.StringVar(&c.RedirectURI, "redirect-uri", c.RedirectURI, "")
	f.StringVar(&c.Timeout, "timeout", c.Timeout, "")
	if e := parse(f, args); e != nil {
		return e
	}
	if e := needArgs(f.Args(), 0); e != nil {
		return e
	}
	if _, e := newClient(c.URL, "", time.Second); e != nil {
		return e
	}
	if d, e := time.ParseDuration(c.Timeout); e != nil || d <= 0 {
		return fail("config", "invalid timeout", 2)
	}
	if a.opt.dry {
		return a.emit(c)
	}
	b, e := json.MarshalIndent(c, "", "  ")
	if e != nil {
		return e
	}
	if e = atomicSecret(a.opt.configFile, b); e != nil {
		return e
	}
	return a.emit(map[string]any{"ok": true, "config_file": a.opt.configFile, "config": c})
}
