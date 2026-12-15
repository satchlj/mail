package mailapi

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	chimw "github.com/go-chi/chi/v5/middleware"

	"github.com/satchlj/mail/internal/notmuch"
	"github.com/satchlj/mail/internal/snooze"
)

const (
	maxSnippetEntries  = 4096
	revisionCacheTTL   = 10 * time.Second
)

// xapianStampPath returns the Xapian database metadata file whose mtime/size
// changes on every notmuch commit, or "" when no standard local Xapian layout
// exists (for example in unit tests using fake notmuch scripts).
func (s *Server) xapianStampPath() string {
	if s.Config == nil || s.Config.MailRoot == "" {
		return ""
	}
	base := filepath.Join(s.Config.MailRoot, ".notmuch", "xapian")
	for _, name := range []string{"iamglass", "iamhoney"} {
		candidate := filepath.Join(base, name)
		if _, err := os.Stat(candidate); err == nil {
			return candidate
		}
	}
	return ""
}

func fileInode(info os.FileInfo) uint64 {
	if st, ok := info.Sys().(*syscall.Stat_t); ok && st != nil {
		return st.Ino
	}
	return 0
}

func (s *Server) invalidateRevisionCache() {
	s.revCacheMu.Lock()
	s.revCacheValid = false
	s.revCacheMu.Unlock()
}

func (s *Server) revisionValue(ctx context.Context) (notmuch.Revision, error) {
	stampPath := s.xapianStampPath()
	if stampPath == "" {
		return s.Notmuch.Revision(ctx)
	}
	st, err := os.Stat(stampPath)
	if err != nil {
		return s.Notmuch.Revision(ctx)
	}
	ino := fileInode(st)
	now := s.now()
	s.revCacheMu.Lock()
	if s.revCacheValid &&
		st.ModTime().Equal(s.revCacheMtime) &&
		st.Size() == s.revCacheSize &&
		ino == s.revCacheIno &&
		now.Sub(s.revCacheChecked) < revisionCacheTTL {
		rev := s.revCacheVal
		s.revCacheMu.Unlock()
		return rev, nil
	}
	s.revCacheMu.Unlock()

	rev, err := s.Notmuch.Revision(ctx)
	if err != nil {
		return notmuch.Revision{}, err
	}
	s.revCacheMu.Lock()
	s.revCacheMtime = st.ModTime()
	s.revCacheSize = st.Size()
	s.revCacheIno = ino
	s.revCacheVal = rev
	s.revCacheChecked = s.now()
	s.revCacheValid = true
	s.revCacheMu.Unlock()
	return rev, nil
}

func (s *Server) cachedCount(ctx context.Context, q, output string, rev int) (int, error) {
	key := output + "\n" + q
	s.countMu.Lock()
	if !s.countRevisionSet || s.countRevision != rev {
		s.counts = map[string]int{}
		s.countRevision = rev
		s.countRevisionSet = true
	}
	if n, ok := s.counts[key]; ok {
		s.countMu.Unlock()
		return n, nil
	}
	s.countMu.Unlock()
	n, err := s.Notmuch.CountOutput(ctx, q, output, true)
	if err != nil {
		return 0, err
	}
	s.countMu.Lock()
	if s.countRevision == rev {
		s.counts[key] = n
	}
	s.countMu.Unlock()
	return n, nil
}

// snoozeByThread caches the parsed snooze.json map keyed by file (mtime, size)
// so /api/search and /api/thread do not re-read and re-parse disk on every hit.
func (s *Server) snoozeByThread() map[string]int64 {
	path := s.Config.SnoozeFile()
	st, err := os.Stat(path)
	exists := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return snooze.ByThread(snooze.Load(path))
	}
	var mtime time.Time
	var size int64
	if exists {
		mtime = st.ModTime()
		size = st.Size()
	}
	s.snoozeCacheMu.Lock()
	if s.snoozeCacheValid &&
		s.snoozeCacheExist == exists &&
		(!exists || (s.snoozeCacheMtime.Equal(mtime) && s.snoozeCacheSize == size)) {
		out := s.snoozeCacheData
		s.snoozeCacheMu.Unlock()
		return out
	}
	s.snoozeCacheMu.Unlock()

	var loaded map[string]int64
	if exists {
		loaded = snooze.ByThread(snooze.Load(path))
	} else {
		loaded = map[string]int64{}
	}
	s.snoozeCacheMu.Lock()
	s.snoozeCacheMtime = mtime
	s.snoozeCacheSize = size
	s.snoozeCacheExist = exists
	s.snoozeCacheValid = true
	s.snoozeCacheData = loaded
	s.snoozeCacheMu.Unlock()
	return loaded
}

func (s *Server) invalidateSnoozeCache() {
	s.snoozeCacheMu.Lock()
	s.snoozeCacheValid = false
	s.snoozeCacheMu.Unlock()
}

func (s *Server) snippetBatch(w http.ResponseWriter, r *http.Request) {
	raw, ok := requiredQuery(w, r, "threads")
	if !ok {
		return
	}
	items := strings.Split(raw, ",")
	if len(items) > 100 {
		items = items[:100]
	}
	type job struct {
		id    string
		stamp int64
	}
	jobs := []job{}
	for _, item := range items {
		if item == "" {
			continue
		}
		id, stampText, _ := strings.Cut(item, ":")
		if !threadIDRE.MatchString(id) {
			jsonError(w, 400, "bad thread id "+pythonRepr(id))
			return
		}
		stamp, _ := strconv.ParseInt(stampText, 10, 64)
		jobs = append(jobs, job{id, stamp})
	}
	result := map[string]string{}
	var mu sync.Mutex
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for _, j := range jobs {
		j := j
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-r.Context().Done():
				return
			}
			v := s.threadSnippet(r.Context(), j.id, j.stamp)
			<-sem
			mu.Lock()
			result[j.id] = v
			mu.Unlock()
		}()
	}
	wg.Wait()
	jsonResponse(w, 200, result)
}

func (s *Server) threadSnippet(ctx context.Context, id string, stamp int64) string {
	key := snippetKey{id, stamp}
	for {
		s.snippetMu.Lock()
		if elem, ok := s.snippets[key]; ok {
			s.snippetList.MoveToFront(elem)
			v := elem.Value.(snippetEntry).value
			s.snippetMu.Unlock()
			return v
		}
		if waitCh, ok := s.snippetInFlight[key]; ok {
			s.snippetMu.Unlock()
			select {
			case <-waitCh:
				continue
			case <-ctx.Done():
				return ""
			}
		}
		doneCh := make(chan struct{})
		s.snippetInFlight[key] = doneCh
		s.snippetMu.Unlock()

		raw, err := reindexOnMissing(ctx, s, func() (json.RawMessage, error) {
			return s.Notmuch.ShowQuery(ctx, `thread:"`+id+`"`, false, true)
		})
		v := ""
		cacheable := false
		if err == nil {
			if forest, perr := parseForest(raw); perr == nil {
				cacheable = true
				if msg := newestMessage(forest); msg != nil {
					v = extractSnippet(msg)
				}
			}
		}

		s.snippetMu.Lock()
		if cacheable {
			if elem, exists := s.snippets[key]; exists {
				elem.Value = snippetEntry{key: key, value: v}
				s.snippetList.MoveToFront(elem)
			} else {
				elem := s.snippetList.PushFront(snippetEntry{key: key, value: v})
				s.snippets[key] = elem
				for s.snippetList.Len() > maxSnippetEntries {
					back := s.snippetList.Back()
					if back == nil {
						break
					}
					old := back.Value.(snippetEntry).key
					s.snippetList.Remove(back)
					delete(s.snippets, old)
				}
			}
		}
		delete(s.snippetInFlight, key)
		close(doneCh)
		s.snippetMu.Unlock()
		return v
	}
}

// reindexOnce runs `notmuch new` under the mutation lock, coalescing concurrent
// stale-path reads so a burst of parallel snippet workers runs `notmuch new`
// once instead of N times.
func (s *Server) reindexOnce(ctx context.Context, seenGen uint64) error {
	s.reindexMu.Lock()
	defer s.reindexMu.Unlock()
	if s.reindexGen != seenGen {
		return nil
	}
	if err := s.withMutationLockContext(ctx, func() error { return s.Notmuch.New(ctx) }); err != nil {
		return err
	}
	s.reindexGen++
	return nil
}

// reindexOnMissing runs read and, if it tripped over an indexed file that no
// longer exists, reconciles the index with notmuch new and tries once more.
func reindexOnMissing[T any](ctx context.Context, s *Server, read func() (T, error)) (T, error) {
	s.reindexMu.Lock()
	gen := s.reindexGen
	s.reindexMu.Unlock()

	v, err := read()
	if !notmuch.IsMissingFile(err) {
		return v, err
	}
	log.Printf("stale_path_read id=%s: %v", safeRequestID(chimw.GetReqID(ctx)), err)
	if newErr := s.reindexOnce(ctx, gen); newErr != nil {
		return v, err
	}
	return read()
}
