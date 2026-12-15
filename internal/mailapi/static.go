package mailapi

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

func (s *Server) notFound(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api" || strings.HasPrefix(r.URL.Path, "/api/") {
		jsonError(w, 404, "Not Found")
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		jsonError(w, 404, "Not Found")
		return
	}
	clean := strings.TrimPrefix(filepath.Clean("/"+r.URL.Path), "/")
	if clean != "" && clean != "." {
		candidate := filepath.Join(s.WebRoot, filepath.FromSlash(clean))
		rel, err := filepath.Rel(s.WebRoot, candidate)
		if err == nil && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && rel != ".." {
			if st, e := os.Stat(candidate); e == nil && !st.IsDir() {
				if strings.HasPrefix(clean, "_app/immutable/") {
					w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
				} else {
					w.Header().Set("Cache-Control", "public, max-age=3600")
				}
				http.ServeFile(w, r, candidate)
				return
			}
		}
	}
	index := filepath.Join(s.WebRoot, "index.html")
	if st, err := os.Stat(index); err == nil && !st.IsDir() {
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		http.ServeFile(w, r, index)
		return
	}
	jsonError(w, 404, "frontend build not found")
}
