package mailapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/satchlj/mail/internal/procrun"
)

const (
	pdfRenderTimeout = 45 * time.Second
	pdfRenderGrace   = 3 * time.Second
	pdfMaxRenders    = 2
)

var (
	errNoPDFBrowser = errors.New("PDF export needs Google Chrome or Chromium on the server")
	errPDFTimeout   = fmt.Errorf("PDF rendering timed out after %s", pdfRenderTimeout)
	// pdfSlots bounds concurrent Chrome processes for the whole process.
	pdfSlots = make(chan struct{}, pdfMaxRenders)
)

// findPDFBrowser resolves the browser for every PDF request, so installing
// Chrome later needs no restart. configured (--pdf-browser) wins; otherwise the
// newest Playwright headless shell (fastest), the usual macOS locations, then PATH. The
// API runs under launchd with a minimal PATH, so the macOS paths are absolute.
func findPDFBrowser(configured string) (string, error) {
	if configured != "" {
		if isExecutableFile(configured) {
			return configured, nil
		}
		if !strings.ContainsRune(configured, os.PathSeparator) {
			if p, err := exec.LookPath(configured); err == nil {
				return p, nil
			}
		}
		return "", fmt.Errorf("PDF export browser %q (--pdf-browser) is not an executable file", configured)
	}
	for _, candidate := range pdfBrowserCandidates() {
		if isExecutableFile(candidate) {
			return candidate, nil
		}
	}
	for _, name := range []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser"} {
		if p, err := exec.LookPath(name); err == nil {
			return p, nil
		}
	}
	return "", errNoPDFBrowser
}

func pdfBrowserCandidates() []string {
	candidates := []string{
		"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
		"/Applications/Chromium.app/Contents/MacOS/Chromium",
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return candidates
	}
	candidates = append(candidates,
		filepath.Join(home, "Applications", "Google Chrome.app", "Contents", "MacOS", "Google Chrome"),
		filepath.Join(home, "Applications", "Chromium.app", "Contents", "MacOS", "Chromium"))
	var shells []string
	for _, pattern := range []string{
		filepath.Join(home, "Library", "Caches", "ms-playwright", "chromium_headless_shell-*", "chrome-*", "chrome-headless-shell"),
		filepath.Join(home, ".cache", "ms-playwright", "chromium_headless_shell-*", "chrome-*", "chrome-headless-shell"),
	} {
		matches, _ := filepath.Glob(pattern)
		shells = append(shells, matches...)
	}
	revision := func(path string) int {
		dir := filepath.Base(filepath.Dir(filepath.Dir(path)))
		n, _ := strconv.Atoi(strings.TrimPrefix(dir, "chromium_headless_shell-"))
		return n
	}
	sort.SliceStable(shells, func(i, j int) bool { return revision(shells[i]) > revision(shells[j]) })
	// The headless shell renders a PDF in ~1s; full Chrome takes ~5s to start.
	return append(shells, candidates...)
}

func isExecutableFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir() && info.Mode().Perm()&0o111 != 0
}

// tailBuffer keeps the last few kilobytes of a command's output for errors.
type tailBuffer struct {
	mu  sync.Mutex
	buf []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - 4096; over > 0 {
		t.buf = append(t.buf[:0], t.buf[over:]...)
	}
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(string(t.buf))
}

// renderPDF prints a standalone HTML document with headless Chrome. The
// document is already self-contained, so the browser gets no network at all:
// every hostname resolves to nothing. procrun kills Chrome's whole process
// group (renderer and GPU helpers included) on timeout or cancellation.
func renderPDF(ctx context.Context, browser string, doc []byte) ([]byte, error) {
	select {
	case pdfSlots <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-pdfSlots }()

	dir, err := os.MkdirTemp("", "unified-mail-pdf-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	in := filepath.Join(dir, "in.html")
	out := filepath.Join(dir, "out.pdf")
	if err := os.WriteFile(in, doc, 0o600); err != nil {
		return nil, err
	}
	argv := []string{
		browser,
		"--headless",
		"--disable-gpu",
		"--no-first-run",
		"--no-default-browser-check",
		"--disable-extensions",
		"--disable-background-networking",
		"--disable-component-update",
		"--disable-sync",
		"--disable-default-apps",
		"--disable-crash-reporter",
		"--disable-breakpad",
		"--use-mock-keychain",
		"--password-store=basic",
		"--mute-audio",
		"--hide-scrollbars",
		"--user-data-dir=" + filepath.Join(dir, "profile"),
		"--no-pdf-header-footer",
		`--host-resolver-rules=MAP * ~NOTFOUND`,
		"--print-to-pdf=" + out,
		(&url.URL{Scheme: "file", Path: in}).String(),
	}
	var output tailBuffer
	res := procrun.Runner{Timeout: pdfRenderTimeout, Grace: pdfRenderGrace}.Run(ctx, argv, dir, os.Environ(), &output)
	switch {
	case res.TimedOut:
		return nil, errPDFTimeout
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case res.Err != nil:
		return nil, fmt.Errorf("browser exited with code %d: %v: %s", res.Code, res.Err, lastLine(output.String()))
	}
	data, err := os.ReadFile(out)
	if err != nil {
		return nil, fmt.Errorf("browser wrote no PDF: %s", lastLine(output.String()))
	}
	if !bytes.HasPrefix(data, []byte("%PDF")) {
		return nil, errors.New("browser output is not a PDF")
	}
	return data, nil
}

func lastLine(s string) string {
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		s = s[i+1:]
	}
	if len(s) > 300 {
		s = s[len(s)-300:]
	}
	return s
}
