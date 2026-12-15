// Package atomicfile provides crash-safe replacement of files and JSON values.
package atomicfile

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// WriteFile writes data to a temporary file beside path, syncs it, and atomically
// renames it over path. The containing directory is created when necessary.
func WriteFile(path string, data []byte, perm fs.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create directory %q: %w", dir, err)
	}

	f, err := os.CreateTemp(dir, "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return fmt.Errorf("create temporary file for %q: %w", path, err)
	}
	tmp := f.Name()
	keep := false
	defer func() {
		_ = f.Close()
		if !keep {
			_ = os.Remove(tmp)
		}
	}()

	if err := f.Chmod(perm); err != nil {
		return fmt.Errorf("chmod temporary file for %q: %w", path, err)
	}
	if _, err := f.Write(data); err != nil {
		return fmt.Errorf("write temporary file for %q: %w", path, err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("sync temporary file for %q: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close temporary file for %q: %w", path, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("replace %q: %w", path, err)
	}
	keep = true

	// Best effort on filesystems that support syncing directories (FUSE,
	// overlayfs, and some network filesystems return EINVAL/ENOSYS/EPERM/EROFS).
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("open directory %q for sync: %w", dir, err)
	}
	defer d.Close()
	if err := d.Sync(); err != nil &&
		!errors.Is(err, syscall.EINVAL) &&
		!errors.Is(err, syscall.ENOSYS) &&
		!errors.Is(err, syscall.EROFS) &&
		!errors.Is(err, syscall.EPERM) &&
		!errors.Is(err, syscall.EBADF) {
		return fmt.Errorf("sync directory %q: %w", dir, err)
	}
	return nil
}

// WriteJSON writes indented JSON followed by a newline using WriteFile.
func WriteJSON(path string, value any, perm fs.FileMode) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return fmt.Errorf("encode JSON for %q: %w", path, err)
	}
	data = append(data, '\n')
	return WriteFile(path, data, perm)
}

// ReadJSON decodes path into value. It returns found=false for a missing file.
func ReadJSON(path string, value any) (found bool, err error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read %q: %w", path, err)
	}
	if err := json.Unmarshal(data, value); err != nil {
		return true, fmt.Errorf("decode JSON %q: %w", path, err)
	}
	return true, nil
}
