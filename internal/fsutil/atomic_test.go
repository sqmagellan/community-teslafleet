package fsutil

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
)

// failSync makes the n-th sync (1 = the file, 2 = the directory) return err and
// records what was synced.
func failSync(t *testing.T, n int, err error) *[]string {
	t.Helper()
	var synced []string
	old := syncFile
	syncFile = func(f *os.File) error {
		synced = append(synced, f.Name())
		if len(synced) == n {
			return err
		}
		return old(f)
	}
	t.Cleanup(func() { syncFile = old })
	return &synced
}

func names(t *testing.T, dir string) []string {
	t.Helper()
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range es {
		out = append(out, e.Name())
	}
	return out
}

func wantFile(t *testing.T, path, want string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil || string(b) != want {
		t.Errorf("%s = %q, %v; want %q", path, b, err, want)
	}
}

func TestAtomicWriteSyncsTheFileThenTheDirectory(t *testing.T) {
	synced := failSync(t, 0, nil)
	dir := filepath.Join(t.TempDir(), "new", "dir")
	path := filepath.Join(dir, "refresh_token")
	for _, v := range []string{"one", "two"} {
		*synced = nil
		if err := AtomicWrite(path, []byte(v), 0o600); err != nil {
			t.Fatal(err)
		}
		wantFile(t, path, v)
		if len(*synced) != 2 || filepath.Dir((*synced)[0]) != dir || (*synced)[0] == path || (*synced)[1] != dir {
			t.Errorf("synced %v, want the temporary file and then %s", *synced, dir)
		}
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, %v; want 0600", fi.Mode(), err)
	}
	if got := names(t, dir); !slices.Equal(got, []string{"refresh_token"}) {
		t.Errorf("left behind: %v", got)
	}
}

func TestAtomicWriteKeepsTheOldFileWhenTheDataCannotBeSynced(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "refresh_token")
	if err := AtomicWrite(path, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	failSync(t, 1, syscall.EIO)
	if err := AtomicWrite(path, []byte("new"), 0o600); !errors.Is(err, syscall.EIO) {
		t.Errorf("err = %v, want EIO", err)
	}
	wantFile(t, path, "old")
	if got := names(t, dir); len(got) != 1 {
		t.Errorf("temporary file left behind: %v", got)
	}
}

func TestAtomicWriteDirectorySync(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want error
	}{
		{"disk error is reported", syscall.EIO, syscall.EIO},
		{"EINVAL: not supported here", syscall.EINVAL, nil},
		{"ENOTSUP: not supported here", syscall.ENOTSUP, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "state.json")
			failSync(t, 2, &os.PathError{Op: "sync", Path: "dir", Err: c.err})
			if err := AtomicWrite(path, []byte("new"), 0o600); !errors.Is(err, c.want) {
				t.Errorf("err = %v, want %v", err, c.want)
			}
			wantFile(t, path, "new")
		})
	}
}

func TestAtomicWriteErrors(t *testing.T) {
	t.Run("target is a directory", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "taken")
		if err := os.MkdirAll(filepath.Join(path, "child"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := AtomicWrite(path, []byte("x"), 0o600); err == nil {
			t.Error("no error for a rename onto a directory")
		}
		if got := names(t, dir); len(got) != 1 {
			t.Errorf("temporary file left behind: %v", got)
		}
	})
	t.Run("parent is a file", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "file")
		if err := os.WriteFile(file, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := AtomicWrite(filepath.Join(file, "x"), []byte("x"), 0o600); err == nil {
			t.Error("no error for a parent that is not a directory")
		}
	})
	t.Run("directory is read-only", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root ignores directory permissions")
		}
		dir := t.TempDir()
		if err := os.Chmod(dir, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
		if err := AtomicWrite(filepath.Join(dir, "x"), []byte("x"), 0o600); !errors.Is(err, os.ErrPermission) {
			t.Errorf("err = %v, want a permission error", err)
		}
	})
}
