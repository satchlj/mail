package mailapi

import (
	"context"
	"encoding/json"
	"mime"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
)

var (
	threadIDRE         = regexp.MustCompile(`^[0-9a-f]{1,64}$`)
	partFilenameUnsafe = regexp.MustCompile(`[\r\n"\\]`)
	safeInlineImages   = map[string]bool{
		"image/png":  true,
		"image/jpeg": true,
		"image/gif":  true,
		"image/webp": true,
		"image/bmp":  true,
		"image/avif": true,
	}
)

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	rev, err := s.revisionValue(r.Context())
	if err != nil {
		jsonError(w, 500, err.Error())
		return
	}
	inbox, err := s.cachedCount(r.Context(), s.presets["unified"]["inbox"], "messages", rev.Revision)
	if err != nil {
		jsonError(w, 500, err.Error())
		return
	}
	unread, err := s.cachedCount(r.Context(), s.presets["unified"]["unread"], "messages", rev.Revision)
	if err != nil {
		jsonError(w, 500, err.Error())
		return
	}
	jsonResponse(w, 200, map[string]any{
		"accounts": readJSONFile(s.Config.StatusFile()),
		"db":       rev,
		"now":      time.Now().Unix(),
		"counts":   map[string]int{"inbox": inbox, "unread": unread},
	})
}

func (s *Server) getQueries(w http.ResponseWriter, r *http.Request) { jsonResponse(w, 200, s.presets) }

func (s *Server) revision(w http.ResponseWriter, r *http.Request) {
	v, err := s.revisionValue(r.Context())
	if err != nil {
		jsonError(w, 500, err.Error())
		return
	}
	jsonResponse(w, 200, v)
}

func (s *Server) changes(w http.ResponseWriter, r *http.Request) {
	since, ok := intQuery(w, r, "since", nil, nil, nil)
	if !ok {
		return
	}
	rev, err := s.revisionValue(r.Context())
	if err != nil {
		jsonError(w, 500, err.Error())
		return
	}
	ids, err := s.Notmuch.ChangedMessageIDs(r.Context(), since, 10000)
	if err != nil {
		jsonError(w, 500, err.Error())
		return
	}
	jsonResponse(w, 200, map[string]any{"revision": rev.Revision, "message_ids": ids})
}

func (s *Server) search(w http.ResponseWriter, r *http.Request) {
	q, ok := requiredQuery(w, r, "q")
	if !ok {
		return
	}
	limit, ok := intQuery(w, r, "limit", ptr(50), ptr(0), ptr(500))
	if !ok {
		return
	}
	offset, ok := intQuery(w, r, "offset", ptr(0), ptr(0), nil)
	if !ok {
		return
	}
	raw, err := s.Notmuch.Search(r.Context(), q, limit, offset, "summary", true)
	if err != nil {
		jsonError(w, 400, err.Error())
		return
	}
	var rows []map[string]any
	if json.Unmarshal(raw, &rows) != nil {
		jsonError(w, 500, "decode notmuch search JSON")
		return
	}
	if rows == nil {
		rows = []map[string]any{}
	}
	s.markInbox(r.Context(), rows)
	s.markSnoozed(rows)
	jsonResponse(w, 200, rows)
}

func (s *Server) markInbox(ctx context.Context, rows []map[string]any) {
	if len(rows) == 0 || s.inboxPredicate == "" {
		for _, row := range rows {
			row["in_inbox"] = false
		}
		return
	}
	ids := []string{}
	for _, row := range rows {
		if id, ok := row["thread"].(string); ok && id != "" {
			ids = append(ids, id)
		}
	}
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = `thread:"` + id + `"`
	}
	raw, err := s.Notmuch.Search(ctx, "("+strings.Join(parts, " or ")+") and ("+s.inboxPredicate+")", len(ids), 0, "threads", false)
	in := map[string]bool{}
	if err == nil {
		var found []string
		if json.Unmarshal(raw, &found) == nil {
			for _, id := range found {
				in[id] = true
			}
		}
	}
	for _, row := range rows {
		id, _ := row["thread"].(string)
		row["in_inbox"] = in[id]
	}
}

func (s *Server) count(w http.ResponseWriter, r *http.Request) {
	q, ok := requiredQuery(w, r, "q")
	if !ok {
		return
	}
	output := r.URL.Query().Get("output")
	if output == "" {
		output = "messages"
	}
	if output != "messages" && output != "threads" {
		jsonError(w, 400, "output must be messages or threads")
		return
	}
	rev, err := s.revisionValue(r.Context())
	if err != nil {
		jsonError(w, 500, err.Error())
		return
	}
	n, err := s.cachedCount(r.Context(), q, output, rev.Revision)
	if err != nil {
		jsonError(w, 400, err.Error())
		return
	}
	jsonResponse(w, 200, map[string]int{"count": n})
}

func (s *Server) thread(w http.ResponseWriter, r *http.Request) {
	id := pathParam(r, "threadID")
	raw, err := reindexOnMissing(r.Context(), s, func() (json.RawMessage, error) { return s.Notmuch.ShowThread(r.Context(), id) })
	if err != nil {
		jsonError(w, 400, err.Error())
		return
	}
	forest, err := parseForest(raw)
	if err != nil {
		jsonError(w, 500, err.Error())
		return
	}
	messages := []simplifiedMessage{}
	for _, tree := range forest {
		flatten(tree, 0, &messages)
	}
	if len(messages) == 0 {
		jsonError(w, 404, "thread not found")
		return
	}
	inbox := false
	if s.inboxPredicate != "" {
		if n, e := s.Notmuch.Count(r.Context(), `thread:"`+id+`" and (`+s.inboxPredicate+`)`); e == nil {
			inbox = n > 0
		}
	}
	response := map[string]any{"thread_id": id, "messages": messages, "in_inbox": inbox}
	if until, ok := s.snoozeByThread()[id]; ok {
		response["snoozed_until"] = until
	}
	jsonResponse(w, 200, response)
}

func (s *Server) message(w http.ResponseWriter, r *http.Request) {
	id := pathParam(r, "messageID")
	raw, err := reindexOnMissing(r.Context(), s, func() (json.RawMessage, error) { return s.Notmuch.ShowMessage(r.Context(), id, true) })
	if err != nil {
		jsonError(w, 400, err.Error())
		return
	}
	forest, err := parseForest(raw)
	if err != nil {
		jsonError(w, 500, err.Error())
		return
	}
	messages := []simplifiedMessage{}
	for _, tree := range forest {
		flatten(tree, 0, &messages)
	}
	if len(messages) == 0 {
		jsonError(w, 404, "message not found")
		return
	}
	jsonResponse(w, 200, messages[0])
}

func (s *Server) part(w http.ResponseWriter, r *http.Request) {
	id := pathParam(r, "messageID")
	partNum, err := strconv.Atoi(chi.URLParam(r, "part"))
	if err != nil {
		jsonError(w, 404, "Not Found")
		return
	}
	data, err := reindexOnMissing(r.Context(), s, func() ([]byte, error) { return s.Notmuch.GetPart(r.Context(), id, partNum) })
	if err != nil {
		jsonError(w, 400, err.Error())
		return
	}
	raw, err := reindexOnMissing(r.Context(), s, func() (json.RawMessage, error) { return s.Notmuch.ShowMessage(r.Context(), id, true) })
	if err != nil {
		jsonError(w, 400, err.Error())
		return
	}
	forest, err := parseForest(raw)
	if err != nil {
		jsonError(w, 500, err.Error())
		return
	}
	ctype := "application/octet-stream"
	fname := ""
	for _, msg := range allMessages(forest) {
		if p, ok := findPart(msg.Body, partNum); ok {
			if p.ContentType != "" {
				ctype = p.ContentType
			}
			fname = p.Filename
			break
		}
	}
	base, _, e := mime.ParseMediaType(ctype)
	if e != nil {
		base = strings.TrimSpace(strings.Split(ctype, ";")[0])
	}
	base = strings.ToLower(base)
	disp := "attachment"
	if safeInlineImages[base] {
		disp = "inline"
	} else if strings.HasPrefix(base, "text/") && base != "text/plain" {
		base = "text/plain"
	}
	if base == "" {
		base = "application/octet-stream"
	}
	if fname != "" {
		fname = partFilenameUnsafe.ReplaceAllString(fname, "_")
		disp += `; filename="` + fname + `"`
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", disp)
	w.Header().Set("Content-Type", base)
	_, _ = w.Write(data)
}
