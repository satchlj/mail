package mailcli

import (
	"encoding/json"
	"flag"
	"io"
	"mime"
	"mime/multipart"
	"net/textproto"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

func (a *app) compose(draft bool, args []string) error {
	f := flags("compose")
	account := f.String("account", "", "")
	subject := f.String("subject", "", "")
	body := f.String("body", "", "")
	bodyFile := f.String("body-file", "", "")
	reply := f.String("reply-to", "", "")
	forward := f.String("forward", "", "")
	replaces := f.String("replaces", "", "")
	references := f.String("references", "", "")
	var to, cc, bcc, attachments stringsFlag
	f.Var(&to, "to", "")
	f.Var(&cc, "cc", "")
	f.Var(&bcc, "bcc", "")
	f.Var(&attachments, "attach", "")
	if e := parse(f, args); e != nil {
		return e
	}
	if e := needArgs(f.Args(), 0); e != nil {
		return e
	}
	if *account == "" {
		return fail("usage", "explicit --account is required", 2)
	}
	if !draft && len(to)+len(cc)+len(bcc) == 0 {
		return fail("usage", "send requires recipients", 2)
	}
	if *reply != "" && *forward != "" {
		return fail("usage", "--reply-to and --forward are mutually exclusive", 2)
	}
	if draft && (len(attachments) > 0 || *forward != "") {
		return fail("usage", "backend drafts do not support attachments or forwarding; use send", 2)
	}
	if !draft && (*replaces != "" || *references != "") {
		return fail("usage", "--replaces and --references apply to draft save", 2)
	}
	if *bodyFile != "" {
		provided := false
		f.Visit(func(v *flag.Flag) {
			if v.Name == "body" {
				provided = true
			}
		})
		if provided {
			return fail("usage", "choose --body or --body-file", 2)
		}
		b, e := readInput(*bodyFile, a.in)
		if e != nil {
			return e
		}
		*body = string(b)
	}
	fields := map[string]string{"account": *account, "to": strings.Join(to, ", "), "cc": strings.Join(cc, ", "), "bcc": strings.Join(bcc, ", "), "subject": *subject, "body": *body}
	if *reply != "" {
		fields["in_reply_to"] = strings.Trim(*reply, "<>")
	}
	if *forward != "" {
		fields["forward_of"] = strings.Trim(*forward, "<>")
	}
	if *replaces != "" {
		fields["replaces"] = strings.Trim(*replaces, "<>")
	}
	if *references != "" {
		fields["references"] = *references
	}
	if draft {
		return a.call("POST", "/api/draft", fields)
	}
	if a.opt.dry {
		return a.emit(map[string]any{"method": "POST", "path": "/api/send", "form": fields, "attachments": attachments})
	}
	// Spool multipart to a private temp file: bounded memory, exact Content-Length,
	// no background goroutine leaks if authentication/network fails mid-upload.
	file, e := os.CreateTemp("", "unified-mail-send-*")
	if e != nil {
		return fail("file", e.Error(), 6)
	}
	defer os.Remove(file.Name())
	defer file.Close()
	w := multipart.NewWriter(file)
	for _, key := range []string{"account", "to", "cc", "bcc", "subject", "body", "in_reply_to", "forward_of"} {
		if v, ok := fields[key]; ok {
			if e = w.WriteField(key, v); e != nil {
				return e
			}
		}
	}
	for _, name := range attachments {
		src, e := os.Open(name)
		if e != nil {
			return fail("file", e.Error(), 6)
		}
		st, e := src.Stat()
		if e != nil {
			src.Close()
			return e
		}
		if !st.Mode().IsRegular() {
			src.Close()
			return fail("file", "attachment must be a regular file", 6)
		}
		if st.Size() > 64<<20 {
			src.Close()
			return fail("file", "encoded send request must fit within 64 MiB", 6)
		}
		h := make(textproto.MIMEHeader)
		h.Set("Content-Disposition", mime.FormatMediaType("form-data", map[string]string{"name": "attachments", "filename": filepath.Base(name)}))
		ctype := mime.TypeByExtension(filepath.Ext(name))
		if ctype == "" {
			ctype = "application/octet-stream"
		}
		h.Set("Content-Type", ctype)
		part, e := w.CreatePart(h)
		if e != nil {
			src.Close()
			return e
		}
		_, e = io.Copy(part, io.LimitReader(src, 64<<20+1))
		src.Close()
		if e != nil {
			return e
		}
		if pos, _ := file.Seek(0, io.SeekCurrent); pos > 64<<20 {
			return fail("file", "encoded send request exceeds 64 MiB", 6)
		}
	}
	if e = w.Close(); e != nil {
		return e
	}
	st, e := file.Stat()
	if e != nil {
		return e
	}
	if st.Size() > 64<<20 {
		return fail("file", "encoded send request exceeds 64 MiB", 6)
	}
	if _, e = file.Seek(0, io.SeekStart); e != nil {
		return e
	}
	if e = a.connect(); e != nil {
		return e
	}
	r, e := a.c.request(a.ctx, "POST", "/api/send", w.FormDataContentType(), file)
	if e != nil {
		return e
	}
	defer r.Body.Close()
	b, e := io.ReadAll(io.LimitReader(r.Body, maxJSON+1))
	if e != nil {
		return &failure{Kind: "transport", Message: "send response interrupted; mail may have been sent; check Sent before retrying", Ambiguous: true, code: 3}
	}
	if !json.Valid(b) {
		return &failure{Kind: "protocol", Message: "send returned a non-JSON response; check Sent before retrying", Ambiguous: true, code: 5}
	}
	return a.emit(json.RawMessage(b))
}

func (a *app) attachment(args []string) error {
	f := flags("attachment")
	out := f.String("output", "", "")
	force := f.Bool("force", false, "")
	if e := parse(f, args); e != nil {
		return e
	}
	if e := needArgs(f.Args(), 2); e != nil {
		return e
	}
	part, e := strconv.Atoi(f.Arg(1))
	if e != nil || part < 1 {
		return fail("usage", "part must be a positive number", 2)
	}
	if *out == "" {
		return fail("usage", "--output FILE|- required", 2)
	}
	path := "/api/message/" + idPath(f.Arg(0)) + "/part/" + strconv.Itoa(part)
	if a.opt.dry {
		return a.emit(map[string]any{"method": "GET", "path": path, "output": *out, "force": *force})
	}
	if e = a.connect(); e != nil {
		return e
	}
	r, e := a.c.request(a.ctx, "GET", path, "", nil)
	if e != nil {
		return e
	}
	defer r.Body.Close()
	if e = writeDownload(r.Body, *out, *force, a.out); e != nil {
		return e
	}
	if *out == "-" {
		return nil
	}
	return a.emit(map[string]any{"ok": true, "output": *out})
}

func (a *app) raw(args []string) error {
	f := flags("request")
	data := f.String("data", "", "")
	out := f.String("output", "", "")
	force := f.Bool("force", false, "")
	if e := parse(f, args); e != nil {
		return e
	}
	if e := needArgs(f.Args(), 2); e != nil {
		return e
	}
	method, path := strings.ToUpper(f.Arg(0)), f.Arg(1)
	if method != "GET" && method != "POST" && method != "PUT" && method != "DELETE" && method != "PATCH" {
		return fail("usage", "unsupported HTTP method", 2)
	}
	if !strings.HasPrefix(path, "/api/") {
		return fail("usage", "path must start with /api/", 2)
	}
	var b json.RawMessage
	if *data != "" {
		var e error
		b, e = jsonInput(*data, a.in)
		if e != nil {
			return e
		}
	}
	if *out == "" {
		if b == nil {
			return a.call(method, path, nil)
		}
		return a.call(method, path, b)
	}
	if a.opt.dry {
		return a.emit(map[string]any{"method": method, "path": path, "body": b, "output": *out, "force": *force})
	}
	if e := a.connect(); e != nil {
		return e
	}
	var body io.Reader
	ctype := ""
	if b != nil {
		body = strings.NewReader(string(b))
		ctype = "application/json"
	}
	r, e := a.c.request(a.ctx, method, path, ctype, body)
	if e != nil {
		return e
	}
	defer r.Body.Close()
	if e = writeDownload(r.Body, *out, *force, a.out); e != nil {
		return e
	}
	if *out == "-" {
		return nil
	}
	return a.emit(map[string]any{"ok": true, "output": *out})
}
