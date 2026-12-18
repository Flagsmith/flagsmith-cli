// Package atomicfile writes files so a reader never sees a partial write.
package atomicfile

import (
	"os"
	"path/filepath"
)

// Write writes raw to path, owner-only: to a temp file renamed into place, so a
// reader sees the old content or the new, never a partial write. The temp file
// is a dot file beside path, so directory listings can tell it apart.
func Write(path string, raw []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+"-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name()) // no-op once the rename succeeds
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
