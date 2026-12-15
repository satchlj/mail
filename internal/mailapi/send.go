package mailapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"mime/multipart"
	"net/http"
	"net/mail"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/satchlj/mail/internal/config"
	mailmessage "github.com/satchlj/mail/internal/message"
	"github.com/satchlj/mail/internal/notmuch"
)

func isASCII(value string) bool {
	for _, r := range value {
		if r > 127 {
			return false
		}
	}
	return true
}

func splitAddresses(raw string) []string {
	var result []string
	for _, value := range strings.Split(raw, ",") {
		if value = strings.TrimSpace(value); value != "" {
			result = append(result, value)
		}
	}
	return result
}

func accountHeaders(account *config.Account, to, cc, bcc, subject string, now func() time.Time) (mailmessage.Headers, error) {
	address := account.Address()
	_, domain, ok := strings.Cut(address, "@")
	if !ok || domain == "" {
		return mailmessage.Headers{}, fmt.Errorf("account %q has no valid send address", account.Name)
	}
	from := address
	if account.DisplayName != "" {
		name := strings.ReplaceAll(strings.ReplaceAll(account.DisplayName, "\r", ""), "\n", "")
		if strings.ContainsAny(name, `()<>@,;:\".[]`) || !isASCII(name) {
			from = (&mail.Address{Name: name, Address: address}).String()
		} else {
			from = name + " <" + address + ">"
		}
	}
	stamp := now()
	mid, err := mailmessage.NewMessageID(domain, stamp)
	if err != nil {
		return mailmessage.Headers{}, err
	}
	return mailmessage.Headers{From: from, To: strings.Join(splitAddresses(to), ", "), Cc: strings.Join(splitAddresses(cc), ", "), Bcc: strings.Join(splitAddresses(bcc), ", "), Subject: subject, Date: stamp, MessageID: mid}, nil
}

func (s *Server) replyReferences(ctx context.Context, originalID string) (string, string) {
	raw, err := reindexOnMissing(ctx, s, func() (json.RawMessage, error) { return s.Notmuch.ShowMessage(ctx, originalID, false) })
	if err != nil {
		return "", ""
	}
	forest, err := parseForest(raw)
	if err != nil {
		return "", ""
	}
	for _, msg := range allMessages(forest) {
		refs := strings.TrimSpace(msg.Headers["References"])
		irt := "<" + originalID + ">"
		if refs == "" {
			return irt, irt
		}
		return irt, refs + " " + irt
	}
	return "<" + originalID + ">", "<" + originalID + ">"
}

const (
	maxSendMultipartBytes int64 = 64 << 20
	multipartMemoryBytes        = 8 << 20
)

var errSendMultipartTooLarge = errors.New("multipart request exceeds the 64 MiB limit")

func parseSendMultipart(w http.ResponseWriter, r *http.Request, limit int64) error {
	if r.ContentLength > limit {
		return errSendMultipartTooLarge
	}
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	err := r.ParseMultipartForm(multipartMemoryBytes)
	var maxBytesError *http.MaxBytesError
	if errors.As(err, &maxBytesError) || errors.Is(err, multipart.ErrMessageTooLarge) {
		return errSendMultipartTooLarge
	}
	return err
}

func uploadedAttachments(r *http.Request) ([]mailmessage.Attachment, error) {
	if r.MultipartForm == nil {
		return nil, nil
	}
	files := r.MultipartForm.File["attachments"]
	result := make([]mailmessage.Attachment, 0, len(files))
	for _, header := range files {
		if header == nil || header.Filename == "" {
			continue
		}
		if header.Size < 0 || header.Size > maxSendMultipartBytes {
			return nil, errSendMultipartTooLarge
		}
		file, err := header.Open()
		if err != nil {
			return nil, err
		}
		data := make([]byte, int(header.Size))
		_, readErr := io.ReadFull(file, data)
		var extra [1]byte
		extraBytes, extraErr := file.Read(extra[:])
		closeErr := file.Close()
		if readErr != nil {
			return nil, readErr
		}
		if extraBytes != 0 {
			return nil, errSendMultipartTooLarge
		}
		if extraErr != nil && !errors.Is(extraErr, io.EOF) {
			return nil, extraErr
		}
		if closeErr != nil {
			return nil, closeErr
		}
		result = append(result, mailmessage.Attachment{MediaType: mailmessage.GuessMediaType(header.Filename, header.Header.Get("Content-Type")), Data: data, Filename: header.Filename})
	}
	return result, nil
}

func (s *Server) runTransport(ctx context.Context, account *config.Account, raw []byte) error {
	argv := account.ExpandedSendArgv(s.Config.MailRoot)
	if len(argv) == 0 {
		return errors.New("send command is not configured")
	}
	ctx, cancel := context.WithTimeout(ctx, s.sendTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Env = s.Notmuch.Env
	cmd.Stdin = bytes.NewReader(raw)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = 250 * time.Millisecond
	var stderr bytes.Buffer
	cmd.Stdout = io.Discard
	cmd.Stderr = &stderr
	err := cmd.Run()
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		secs := int(s.sendTimeout.Round(time.Second) / time.Second)
		if secs <= 0 {
			return fmt.Errorf("send timed out after %s", s.sendTimeout)
		}
		return fmt.Errorf("send timed out after %d seconds", secs)
	}
	if err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail == "" {
			detail = err.Error()
		}
		return errors.New(detail)
	}
	return nil
}

// maildirHostname returns the local hostname sanitized for a Maildir filename
// (replacing "/" and ":" per the Maildir spec).
func maildirHostname() string {
	host, err := os.Hostname()
	if err != nil || strings.TrimSpace(host) == "" {
		return "localhost"
	}
	r := strings.NewReplacer("/", "\\057", ":", "\\072", " ", "_")
	return r.Replace(strings.TrimSpace(host))
}

func writeSentCopy(dir string, raw []byte, now time.Time) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	base := fmt.Sprintf("%d.%d_api.%s", now.Unix(), os.Getpid(), maildirHostname())
	for collision := 0; ; collision++ {
		stem := base
		if collision > 0 {
			stem = fmt.Sprintf("%s.%d", base, collision)
		}
		path := filepath.Join(dir, stem+":2,S")
		file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		_, writeErr := file.Write(raw)
		closeErr := file.Close()
		if writeErr != nil || closeErr != nil {
			_ = os.Remove(path)
			if writeErr != nil {
				return "", writeErr
			}
			return "", closeErr
		}
		return path, nil
	}
}

func (s *Server) send(w http.ResponseWriter, r *http.Request) {
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	var parseErr error
	if mediaType == "multipart/form-data" {
		parseErr = parseSendMultipart(w, r, maxSendMultipartBytes)
		if r.MultipartForm != nil {
			defer r.MultipartForm.RemoveAll()
		}
	} else {
		parseErr = r.ParseForm()
	}
	if parseErr != nil {
		if errors.Is(parseErr, errSendMultipartTooLarge) {
			_ = r.Body.Close()
			jsonError(w, http.StatusRequestEntityTooLarge, errSendMultipartTooLarge.Error())
		} else {
			jsonError(w, 422, "There was an error parsing the body")
		}
		return
	}
	for _, required := range []string{"account", "to"} {
		if _, ok := r.PostForm[required]; !ok {
			validationError(w, "body", required, "missing", "Field required", nil)
			return
		}
	}
	accountValue := r.FormValue("account")
	s.settingsMu.RLock()
	account := s.Config.AccountForFrom(accountValue)
	if account == nil {
		s.settingsMu.RUnlock()
		jsonError(w, 400, "unknown account "+pythonRepr(accountValue))
		return
	}
	headers, err := accountHeaders(account, r.FormValue("to"), r.FormValue("cc"), r.FormValue("bcc"), r.FormValue("subject"), s.now)
	s.settingsMu.RUnlock()
	if err != nil {
		jsonError(w, 500, err.Error())
		return
	}
	if original := r.FormValue("in_reply_to"); original != "" {
		headers.InReplyTo, headers.References = s.replyReferences(r.Context(), original)
	}
	attachments, err := uploadedAttachments(r)
	if err != nil {
		if errors.Is(err, errSendMultipartTooLarge) {
			jsonError(w, http.StatusRequestEntityTooLarge, errSendMultipartTooLarge.Error())
		} else {
			jsonError(w, 400, err.Error())
		}
		return
	}
	var raw []byte
	if originalID := r.FormValue("forward_of"); originalID != "" {
		originalRaw, readErr := reindexOnMissing(r.Context(), s, func() ([]byte, error) { return s.Notmuch.RawMessage(r.Context(), originalID) })
		if readErr != nil {
			jsonError(w, 400, readErr.Error())
			return
		}
		original, parseErr := mailmessage.ParseOriginal(originalRaw)
		if parseErr != nil {
			jsonError(w, 400, parseErr.Error())
			return
		}
		raw, err = mailmessage.BuildForward(headers, r.FormValue("body"), original, attachments)
	} else {
		raw, err = mailmessage.Build(headers, r.FormValue("body"), attachments)
	}
	if err != nil {
		jsonError(w, 500, err.Error())
		return
	}
	warning, err := s.deliver(r.Context(), account, raw)
	if err != nil {
		jsonError(w, 502, "send failed: "+err.Error())
		return
	}
	response := map[string]any{"ok": true, "message_id": headers.MessageID}
	if warning != "" {
		response["warning"] = warning
	}
	jsonResponse(w, 200, response)
}

// deliver hands a built message to account's transport and does the local
// follow-up a send needs. An error means the transport refused the message and
// nothing was delivered; once it is accepted, later failures are only a
// warning, because nothing local can un-deliver it.
func (s *Server) deliver(ctx context.Context, account *config.Account, raw []byte) (string, error) {
	warning := ""
	if account.Kind == config.KindMBSync {
		// The transport is a network call to msmtp and holds no local state, so
		// it runs outside the mutation lock; only the Sent copy and the index
		// update need it. Once msmtp has accepted the message nothing local can
		// un-deliver it, so every later failure — including a lock that never
		// came free — is reported as a warning on a successful send.
		if err := s.runTransport(ctx, account, raw); err != nil {
			return "", err
		}
		err := s.withMutationLock(func() error {
			folder := account.Folders["sent"]
			if folder == "" {
				folder = "Sent"
			}
			dir := filepath.Join(s.Config.MailRoot, account.PathSegment, folder, "cur")
			if _, err := writeSentCopy(dir, raw, s.now()); err != nil {
				return err
			}
			return s.Notmuch.New(ctx)
		})
		if err != nil {
			log.Printf("post-delivery Sent copy or index update failed for account %q: %v", account.Name, err)
			warning = "message was delivered, but local follow-up processing failed"
		}
	} else if err := s.runTransport(ctx, account, raw); err != nil {
		return "", err
	}
	if warning == "" {
		// The sync is debounced and can no longer fail here: the message is
		// already delivered and indexed, and pushing the Sent copy is the next
		// run's work whether or not this one starts.
		s.triggerSync(account.Name)
	}
	return warning, nil
}

func draftFolder(account *config.Account) string {
	if account.Kind == config.KindLieer {
		return account.PathSegment + "/mail"
	}
	if folder := account.FolderPath("drafts"); folder != "" {
		return folder
	}
	return account.PathSegment + "/Drafts"
}

type draftRequest struct {
	Account    *string `json:"account"`
	To         string  `json:"to"`
	Cc         string  `json:"cc"`
	Bcc        string  `json:"bcc"`
	Subject    string  `json:"subject"`
	Body       string  `json:"body"`
	InReplyTo  *string `json:"in_reply_to"`
	References *string `json:"references"`
	Replaces   *string `json:"replaces"`
}

func decodeDraft(w http.ResponseWriter, r *http.Request) (draftRequest, bool) {
	var req draftRequest
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(&req); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			jsonError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return req, false
		}
		jsonError(w, 422, "JSON decode error")
		return req, false
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		jsonError(w, 422, "JSON decode error")
		return req, false
	}
	if req.Account == nil {
		validationError(w, "body", "account", "missing", "Field required", nil)
		return req, false
	}
	return req, true
}

func trimMessageID(id string) string { return strings.Trim(strings.TrimSpace(id), "<>") }

func pathInside(root, candidate string) bool {
	rel, err := filepath.Rel(root, candidate)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func physicallyMarkedDraft(path string) bool {
	if _, flags, ok := strings.Cut(filepath.Base(path), ":2,"); ok && strings.Contains(flags, "D") {
		return true
	}
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	message, err := mail.ReadMessage(file)
	return err == nil && message.Header.Get("X-Unified-Mail-Draft") == "1"
}

func (s *Server) safeDraftFiles(ctx context.Context, id string) ([]string, bool, error) {
	quoted, err := quoteMessageID(id)
	if err != nil {
		return nil, false, err
	}
	files, err := s.Notmuch.MessageFiles(ctx, quoted+" and tag:draft")
	if err != nil {
		return nil, false, err
	}
	var safe []string
	for _, candidate := range files {
		resolved, err := filepath.EvalSymlinks(candidate)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, false, err
		}
		for _, account := range s.Config.Accounts {
			root, err := filepath.EvalSymlinks(filepath.Join(s.Config.MailRoot, account.PathSegment))
			if err != nil || !pathInside(root, resolved) {
				continue
			}
			if account.Kind == config.KindMBSync {
				drafts := account.Folders["drafts"]
				if drafts == "" {
					drafts = "Drafts"
				}
				draftRoot, err := filepath.EvalSymlinks(filepath.Join(root, drafts))
				if err == nil && pathInside(draftRoot, resolved) {
					safe = append(safe, resolved)
				}
			} else if physicallyMarkedDraft(resolved) {
				safe = append(safe, resolved)
			}
			break
		}
	}
	return safe, len(files) > 0, nil
}

func (s *Server) unlinkDraft(ctx context.Context, id string) (bool, error) {
	files, indexed, err := s.safeDraftFiles(ctx, id)
	if err != nil {
		return false, err
	}
	removed := false
	for _, path := range files {
		err := os.Remove(path)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return removed, err
		}
		if err == nil {
			removed = true
		}
	}
	if indexed {
		return removed, s.Notmuch.New(ctx)
	}
	return false, nil
}

func (s *Server) saveDraft(w http.ResponseWriter, r *http.Request) {
	req, ok := decodeDraft(w, r)
	if !ok {
		return
	}
	s.settingsMu.RLock()
	account := s.Config.AccountForFrom(*req.Account)
	if account == nil {
		s.settingsMu.RUnlock()
		jsonError(w, 400, "unknown account "+pythonRepr(*req.Account))
		return
	}
	headers, err := accountHeaders(account, req.To, req.Cc, req.Bcc, req.Subject, s.now)
	s.settingsMu.RUnlock()
	if err != nil {
		jsonError(w, 500, err.Error())
		return
	}
	if req.InReplyTo != nil && *req.InReplyTo != "" {
		id := trimMessageID(*req.InReplyTo)
		headers.InReplyTo = "<" + id + ">"
	}
	if req.References != nil {
		headers.References = *req.References
	}
	headers.Draft = true
	raw, err := mailmessage.Build(headers, req.Body, nil)
	if err != nil {
		jsonError(w, 500, err.Error())
		return
	}
	mid := trimMessageID(headers.MessageID)
	var thread any
	err = s.withMutationLockContext(r.Context(), func() error {
		if err := s.Notmuch.Insert(r.Context(), raw, draftFolder(account), []string{"draft", account.Tag}, []string{"new", "unread"}); err != nil {
			return err
		}
		if req.Replaces != nil && *req.Replaces != "" {
			old := trimMessageID(*req.Replaces)
			quoted, quoteErr := quoteMessageID(old)
			if quoteErr != nil {
				return quoteErr
			}
			if count, countErr := s.Notmuch.Count(r.Context(), quoted+" and tag:draft"); countErr == nil && count > 0 {
				if _, unlinkErr := s.unlinkDraft(r.Context(), old); unlinkErr != nil {
					var nmErr *notmuch.Error
					if !errors.As(unlinkErr, &nmErr) {
						return unlinkErr
					}
				}
			}
		}
		rawThreads, searchErr := s.Notmuch.Search(r.Context(), `id:"`+mid+`"`, 1, 0, "threads", false)
		if searchErr == nil {
			var threads []string
			if json.Unmarshal(rawThreads, &threads) == nil && len(threads) > 0 {
				thread = threads[0]
			}
		}
		return nil
	})
	if err != nil {
		writeMutationError(w, err)
		return
	}
	jsonResponse(w, 200, map[string]any{"id": mid, "thread": thread})
}

func (s *Server) deleteDraft(w http.ResponseWriter, r *http.Request) {
	mid := trimMessageID(pathParam(r, "*"))
	err := s.withMutationLockContext(r.Context(), func() error {
		quoted, err := quoteMessageID(mid)
		if err != nil {
			return err
		}
		exists, err := s.Notmuch.Count(r.Context(), quoted)
		if err != nil {
			return err
		}
		if exists == 0 {
			return draftHTTPError{404, "draft not found"}
		}
		drafts, err := s.Notmuch.Count(r.Context(), quoted+" and tag:draft")
		if err != nil {
			return err
		}
		if drafts == 0 {
			return draftHTTPError{409, "message is not a draft"}
		}
		_, err = s.unlinkDraft(r.Context(), mid)
		return err
	})
	var httpErr draftHTTPError
	if errors.As(err, &httpErr) {
		jsonError(w, httpErr.status, httpErr.detail)
		return
	}
	if err != nil {
		writeMutationError(w, err)
		return
	}
	jsonResponse(w, 200, map[string]any{"ok": true})
}

type draftHTTPError struct {
	status int
	detail string
}

func (e draftHTTPError) Error() string { return e.detail }
