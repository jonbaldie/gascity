//go:build aix || darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris

package fsys

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestOSFSReadRegularFileAcceptsRegularFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	want := []byte("regular data\n")
	if err := os.WriteFile(path, want, 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	got, err := (OSFS{}).ReadRegularFile(path)
	if err != nil {
		t.Fatalf("ReadRegularFile: %v", err)
	}
	if string(got) != string(want) {
		t.Fatalf("content = %q, want %q", got, want)
	}
}

func TestOSFSReadRegularFileRejectsSymlinkDirectoryAndMissingPath(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	link := filepath.Join(dir, "link")
	if err := os.WriteFile(target, []byte("target"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("Symlink: %v", err)
	}

	_, err := (OSFS{}).ReadRegularFile(link)
	assertOpenPathError(t, err, link)

	_, err = (OSFS{}).ReadRegularFile(dir)
	assertOpenPathError(t, err, dir)
	if !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("directory error = %v, want os.ErrInvalid", err)
	}

	missing := filepath.Join(dir, "missing")
	_, err = (OSFS{}).ReadRegularFile(missing)
	assertOpenPathError(t, err, missing)
	if !os.IsNotExist(err) {
		t.Fatalf("missing error = %v, want not-exist", err)
	}
}

func assertOpenPathError(t *testing.T, err error, path string) {
	t.Helper()
	if err == nil {
		t.Fatalf("ReadRegularFile(%q) returned nil error", path)
	}
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) || pathErr.Op != "open" || pathErr.Path != path {
		t.Fatalf("error = %v, want open PathError for %q", err, path)
	}
}
