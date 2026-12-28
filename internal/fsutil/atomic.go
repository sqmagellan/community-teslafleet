// Package fsutil provides small filesystem helpers shared across packages.
package fsutil

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// syncFile is (*os.File).Sync; a variable so tests can make it fail.
var syncFile = (*os.File).Sync

// AtomicWrite replaces path with b using a unique sibling temporary file,
// setting mode before renaming into place.
//
// The write is durable, not only atomic. A rename can reach the disk before the
// data it points at, so a power cut shortly after it used to be able to leave an
// empty or missing file. For the rotated refresh token that means the credential
// is gone: Tesla has already retired the previous one. The file is therefore
// synced before the rename and the directory after it.
//
// If the directory sync fails, path already holds b but the error is returned,
// because the replacement may not survive a power cut.
func AtomicWrite(path string, b []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmp)
		}
	}()
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Chmod(mode); err != nil {
		_ = f.Close()
		return err
	}
	if err := syncFile(f); err != nil {
		_ = f.Close()
		return fmt.Errorf("sync %s: %w", tmp, err)
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	ok = true
	return syncDir(dir)
}

// syncDir makes a rename inside dir durable. Filesystems that cannot sync a
// directory (some network and FUSE mounts) answer EINVAL or ENOTSUP; there is
// nothing more to do on those, and the write itself succeeded.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("open %s to sync it: %w", dir, err)
	}
	err = syncFile(d)
	_ = d.Close()
	if err != nil && !errors.Is(err, syscall.EINVAL) && !errors.Is(err, syscall.ENOTSUP) {
		return fmt.Errorf("sync %s: %w", dir, err)
	}
	return nil
}
