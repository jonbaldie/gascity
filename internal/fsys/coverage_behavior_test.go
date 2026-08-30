package fsys

import (
	"errors"
	"os"
	"path/filepath"
	"sort"
	"testing"
)

func TestWriteFileAtomicReportsStageErrorsAndCleansUp(t *testing.T) {
	injected := errors.New("injected failure")

	t.Run("write", func(t *testing.T) {
		fake := NewFake()
		fs := &atomicFailureFS{FS: fake, writeErr: injected}

		err := WriteFileAtomic(fs, "/out.txt", []byte("data"), 0o644)
		if !errors.Is(err, injected) || err.Error() != "writing temp file: injected failure" {
			t.Fatalf("error = %v, want contextual write error", err)
		}
		if len(fs.removes) != 0 {
			t.Fatalf("cleanup calls = %v, want none", fs.removes)
		}
	})

	t.Run("chmod", func(t *testing.T) {
		fake := NewFake()
		fs := &atomicFailureFS{FS: fake, chmodErr: injected}

		err := WriteFileAtomic(fs, "/out.txt", []byte("data"), 0o644)
		if !errors.Is(err, injected) || err.Error() != "chmod temp file: injected failure" {
			t.Fatalf("error = %v, want contextual chmod error", err)
		}
		if len(fs.removes) != 1 {
			t.Fatalf("cleanup calls = %v, want one", fs.removes)
		}
		if _, ok := fake.Files[fs.removes[0]]; ok {
			t.Fatalf("temporary file %q remains after chmod failure", fs.removes[0])
		}
	})

	t.Run("rename", func(t *testing.T) {
		fake := NewFake()
		fs := &atomicFailureFS{FS: fake, renameErr: injected}

		err := WriteFileAtomic(fs, "/out.txt", []byte("data"), 0o644)
		if !errors.Is(err, injected) || err.Error() != "renaming temp file: injected failure" {
			t.Fatalf("error = %v, want contextual rename error", err)
		}
		if len(fs.removes) != 1 {
			t.Fatalf("cleanup calls = %v, want one", fs.removes)
		}
		if _, ok := fake.Files[fs.removes[0]]; ok {
			t.Fatalf("temporary file %q remains after rename failure", fs.removes[0])
		}
	})

	t.Run("cleanup error does not replace stage error", func(t *testing.T) {
		fake := NewFake()
		fs := &atomicFailureFS{FS: fake, chmodErr: injected, removeErr: errors.New("cleanup failed")}

		err := WriteFileAtomic(fs, "/out.txt", []byte("data"), 0o644)
		if !errors.Is(err, injected) || err.Error() != "chmod temp file: injected failure" {
			t.Fatalf("error = %v, want original chmod error", err)
		}
		if len(fs.removes) != 1 {
			t.Fatalf("cleanup calls = %v, want one", fs.removes)
		}
	})
}

func TestAtomicWritersProceedWhenExistingPathCannotBeRead(t *testing.T) {
	injected := errors.New("cannot inspect")
	for _, test := range []struct {
		name  string
		write func(FS, string, []byte, os.FileMode) error
	}{
		{name: "content", write: WriteFileIfChangedAtomic},
		{name: "content or mode", write: WriteFileIfContentOrModeChangedAtomic},
	} {
		t.Run(test.name, func(t *testing.T) {
			fake := NewFake()
			fake.Errors["/out.txt"] = injected
			if err := test.write(fake, "/out.txt", []byte("data"), 0o644); err != nil {
				t.Fatalf("write: %v", err)
			}
			if string(fake.Files["/out.txt"]) != "data" {
				t.Fatalf("content = %q, want data", fake.Files["/out.txt"])
			}
		})
	}
}

func TestReadRegularFileSnapshotWithoutReaderReturnsInvalidPathError(t *testing.T) {
	fs := snapshotlessFS{FS: NewFake()}
	_, err := readRegularFileSnapshot(fs, "/missing")
	if err == nil || !errors.Is(err, os.ErrInvalid) {
		t.Fatalf("error = %v, want os.ErrInvalid", err)
	}
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) || pathErr.Op != "open" || pathErr.Path != "/missing" {
		t.Fatalf("error = %v, want open path error", err)
	}
}

func TestAtomicWritersRejectAnInvalidFirstObservation(t *testing.T) {
	data := []byte("data")
	id := fileIdentity{dev: 3, ino: 4}
	for _, test := range []struct {
		name  string
		first os.FileInfo
		err   error
	}{
		{name: "stat error", err: errors.New("stat changed")},
		{name: "non-regular", first: fakeFileInfo{data: fakeFileInfoData{dir: true}}},
	} {
		t.Run(test.name, func(t *testing.T) {
			fs := &sequenceAtomicFS{
				Fake: NewFake(),
				lstat: []sequenceLstatResult{
					{info: test.first, err: test.err},
					{info: identityFileInfo{mode: 0o644, id: id}},
				},
				snapshot: regularFileSnapshot{data: data, id: id, hasID: true},
			}
			if err := WriteFileIfChangedAtomic(fs, "/out", data, 0o644); err != nil {
				t.Fatalf("WriteFileIfChangedAtomic: %v", err)
			}
			if fs.writes != 1 {
				t.Fatalf("write calls = %d, want one replacement write", fs.writes)
			}
		})
	}
}

func TestAtomicWritersRejectAnInvalidSnapshot(t *testing.T) {
	data := []byte("data")
	id := fileIdentity{dev: 5, ino: 6}
	fs := &sequenceAtomicFS{
		Fake: NewFake(),
		lstat: []sequenceLstatResult{
			{info: identityFileInfo{mode: 0o644, id: id}},
			{info: identityFileInfo{mode: 0o644, id: id}},
		},
		snapshot:    regularFileSnapshot{data: data, id: id, hasID: true},
		snapshotErr: errors.New("read changed"),
	}
	if err := WriteFileIfChangedAtomic(fs, "/out", data, 0o644); err != nil {
		t.Fatalf("WriteFileIfChangedAtomic: %v", err)
	}
	if fs.writes != 1 {
		t.Fatalf("write calls = %d, want one replacement write", fs.writes)
	}
}

func TestAtomicWritersRequireSnapshotIdentity(t *testing.T) {
	zero := fileIdentity{}
	fs := &sequenceAtomicFS{
		Fake: NewFake(),
		lstat: []sequenceLstatResult{
			{info: identityFileInfo{mode: 0o644, id: zero}},
			{info: identityFileInfo{mode: 0o644, id: zero}},
		},
		snapshot: regularFileSnapshot{data: []byte("data"), id: zero},
	}
	if err := WriteFileIfChangedAtomic(fs, "/out", []byte("data"), 0o644); err != nil {
		t.Fatalf("WriteFileIfChangedAtomic: %v", err)
	}
	if fs.writes != 1 {
		t.Fatalf("write calls = %d, want one replacement write", fs.writes)
	}
}

func TestAtomicModeAndIdentityHelpers(t *testing.T) {
	if got := comparableMode(0o777 | os.ModeSetuid | os.ModeSetgid | os.ModeSticky | os.ModeDir); got != 0o777|os.ModeSetuid|os.ModeSetgid|os.ModeSticky {
		t.Fatalf("comparableMode = %v, want permission and special bits", got)
	}
	if regularFileWithMode(fakeFileInfo{data: fakeFileInfoData{mode: 0o644, dir: true}}, 0o644, false) {
		t.Fatal("directory reported as regular file")
	}
	if regularFileWithMode(fakeFileInfo{data: fakeFileInfoData{mode: 0o644}}, 0o755, true) {
		t.Fatal("mode mismatch reported as unchanged")
	}
	if !regularFileWithMode(fakeFileInfo{data: fakeFileInfoData{mode: 0o644}}, 0o644, true) {
		t.Fatal("matching regular file reported as changed")
	}

	tests := []struct {
		name string
		sys  any
		ok   bool
	}{
		{name: "nil", sys: nil},
		{name: "missing fields", sys: struct{ Name string }{Name: "x"}},
		{name: "missing inode", sys: struct{ Dev uint64 }{Dev: 1}},
		{name: "missing device", sys: struct{ Ino uint64 }{Ino: 1}},
		{name: "wrong device kind", sys: struct {
			Dev string
			Ino uint64
		}{Dev: "x", Ino: 1}},
		{name: "wrong inode kind", sys: struct {
			Dev uint64
			Ino string
		}{Dev: 1, Ino: "x"}},
		{name: "values", sys: struct {
			Dev uintptr
			Ino int16
		}{Dev: 7, Ino: 11}, ok: true},
		{name: "nil pointer", sys: (*struct{ Dev, Ino uint64 })(nil)},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			id, ok := fileIdentityFromSys(tt.sys)
			if ok != tt.ok {
				t.Fatalf("ok = %v, want %v (id=%#v)", ok, tt.ok, id)
			}
		})
	}
}

func TestFakeReadAndRegularFileOperations(t *testing.T) {
	f := NewFake()
	f.Files["/file"] = []byte("data")
	f.Dirs["/dir"] = true
	f.Symlinks["/link"] = "/file"
	f.Errors["/error"] = errors.New("read failed")

	data, err := f.ReadFile("/file")
	if err != nil || string(data) != "data" {
		t.Fatalf("ReadFile = %q, %v", data, err)
	}
	data[0] = 'X'
	if string(f.Files["/file"]) != "data" {
		t.Fatal("ReadFile returned mutable backing data")
	}
	_, err = f.ReadFile("/missing")
	requirePathError(t, err, "read", "/missing", os.ErrNotExist)
	if _, err := f.ReadFile("/error"); !errors.Is(err, f.Errors["/error"]) {
		t.Fatalf("injected ReadFile error = %v, want %v", err, f.Errors["/error"])
	}

	data, err = f.ReadRegularFile("/file")
	if err != nil || string(data) != "data" {
		t.Fatalf("ReadRegularFile = %q, %v", data, err)
	}
	for _, path := range []string{"/link", "/dir"} {
		_, err := f.ReadRegularFile(path)
		requirePathError(t, err, "open", path, os.ErrInvalid)
	}
	_, err = f.ReadRegularFile("/missing")
	requirePathError(t, err, "open", "/missing", os.ErrNotExist)
	if _, err := f.ReadRegularFile("/error"); !errors.Is(err, f.Errors["/error"]) {
		t.Fatalf("injected ReadRegularFile error = %v, want %v", err, f.Errors["/error"])
	}

	snapshot, err := f.readRegularFileSnapshot("/file")
	if err != nil || !snapshot.hasID || string(snapshot.data) != "data" {
		t.Fatalf("snapshot = %#v, err=%v", snapshot, err)
	}
	if _, err := f.readRegularFileSnapshot("/error"); !errors.Is(err, f.Errors["/error"]) {
		t.Fatalf("injected snapshot error = %v, want %v", err, f.Errors["/error"])
	}
}

func TestFakeRecordsReadAndMutationCalls(t *testing.T) {
	f := NewFake()
	if err := f.MkdirAll("/dir", 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := f.WriteFile("/dir/file", []byte("x"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if _, err := f.ReadFile("/dir/file"); err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if _, err := f.ReadRegularFile("/dir/file"); err != nil {
		t.Fatalf("ReadRegularFile: %v", err)
	}
	if _, err := f.Stat("/dir/file"); err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if _, err := f.Lstat("/dir/file"); err != nil {
		t.Fatalf("Lstat: %v", err)
	}
	if _, err := f.ReadDir("/dir"); err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if err := f.Chmod("/dir/file", 0o600); err != nil {
		t.Fatalf("Chmod: %v", err)
	}
	if err := f.Rename("/dir/file", "/dir/renamed"); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	if err := f.Remove("/dir/renamed"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	for _, method := range []string{"MkdirAll", "WriteFile", "ReadFile", "ReadRegularFile", "Stat", "Lstat", "ReadDir", "Chmod", "Rename", "Remove"} {
		found := false
		for _, call := range f.Calls {
			if call.Method == method {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("Calls = %+v, missing %s", f.Calls, method)
		}
	}
}

func TestFakeStatAndLstatSymlinksAndErrors(t *testing.T) {
	f := NewFake()
	f.Files["/file"] = []byte("data")
	f.Dirs["/dir"] = true
	f.Symlinks["/file-link"] = "/file"
	f.Symlinks["/dir-link"] = "/dir"
	f.Symlinks["/missing-link"] = "/missing"
	f.Errors["/error"] = errors.New("stat failed")

	f.Modes["/file"] = 0o611
	f.Modes["/dir"] = 0o722
	for _, test := range []struct {
		path   string
		dir    bool
		size   int64
		mode   os.FileMode
		target string
	}{
		{path: "/file-link", size: 4, mode: 0o611, target: "/file"},
		{path: "/dir-link", dir: true, mode: 0o722, target: "/dir"},
	} {
		path := test.path
		info, err := f.Stat(path)
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			t.Fatalf("Stat(%q) = %v, %v; want followed target", path, info, err)
		}
		if info.Name() != filepath.Base(path) || info.IsDir() != test.dir || info.Size() != test.size || info.Mode().Perm() != test.mode {
			t.Fatalf("Stat(%q) metadata = name=%q dir=%v size=%d mode=%o", path, info.Name(), info.IsDir(), info.Size(), info.Mode().Perm())
		}
		id, ok := fileIdentityFromInfo(info)
		if !ok || id != fakeIdentity(test.target) {
			t.Fatalf("Stat(%q) identity = %#v, %v; want %#v", path, id, ok, fakeIdentity(test.target))
		}
	}
	_, err := f.Stat("/missing-link")
	requirePathError(t, err, "stat", "/missing-link", os.ErrNotExist)
	if _, err := f.Stat("/error"); err == nil {
		t.Fatal("injected Stat error was ignored")
	}

	info, err := f.Lstat("/file-link")
	if err != nil || info.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("Lstat symlink = %v, %v; want symlink", info, err)
	}
	if info.Name() != "file-link" || info.Size() != 0 || info.Sys() == nil {
		t.Fatalf("Lstat symlink metadata = name=%q size=%d sys=%v", info.Name(), info.Size(), info.Sys())
	}
	id, ok := fileIdentityFromInfo(info)
	if !ok || id != fakeIdentity("/file-link") {
		t.Fatalf("Lstat symlink identity = %#v, %v; want %#v", id, ok, fakeIdentity("/file-link"))
	}
	for _, path := range []string{"/file", "/dir"} {
		info, err := f.Lstat(path)
		if err != nil {
			t.Fatalf("Lstat(%q): %v", path, err)
		}
		if info.Name() != filepath.Base(path) || info.IsDir() != (path == "/dir") || info.Sys() == nil {
			t.Fatalf("Lstat(%q) metadata = %#v", path, info)
		}
	}
	_, err = f.Lstat("/missing")
	requirePathError(t, err, "lstat", "/missing", os.ErrNotExist)
}

func TestFakeInitializesNilMapsAndTracksModes(t *testing.T) {
	f := &Fake{}
	for _, path := range []string{".", "/"} {
		if err := f.MkdirAll(path, 0o755); err != nil {
			t.Fatalf("MkdirAll(%q): %v", path, err)
		}
		if f.Dirs[path] {
			t.Fatalf("MkdirAll(%q) recorded a root marker", path)
		}
	}
	if err := f.MkdirAll("/a/b", 0o750); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if f.Modes["/a"] != 0o750 || f.Modes["/a/b"] != 0o750 {
		t.Fatalf("directory modes = %#v, want 0750", f.Modes)
	}
	if err := f.WriteFile("/a/file", []byte("x"), 0o640); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if f.Modes["/a/file"] != 0o640 {
		t.Fatalf("file mode = %v, want 0640", f.Modes["/a/file"])
	}
	if err := f.Chmod("/a", 0o700); err != nil {
		t.Fatalf("Chmod directory: %v", err)
	}
	if f.Modes["/a"] != 0o700 {
		t.Fatalf("directory mode after Chmod = %v, want 0700", f.Modes["/a"])
	}
	if _, err := f.ReadFile("/a/file"); err != nil {
		t.Fatalf("ReadFile after map initialization: %v", err)
	}
}

func TestFakeReadDirNormalizesPathsAndDeduplicatesEntries(t *testing.T) {
	f := NewFake()
	f.Dirs["/city/rigs/alpha"] = true
	f.Files["/city/rigs/alpha"] = []byte("same name entry")
	f.Files["/city/rigs/beta"] = []byte("b")
	f.Dirs["/city/rigs/gamma"] = true
	f.Modes["/city/rigs/gamma"] = 0o700

	entries, err := f.ReadDir("/city/./rigs")
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	if len(entries) != 3 {
		t.Fatalf("entries = %d, want 3: %#v", len(entries), entries)
	}
	got := make([]string, len(entries))
	for i, entry := range entries {
		got[i] = entry.Name()
	}
	if !sort.StringsAreSorted(got) || got[0] != "alpha" || got[1] != "beta" || got[2] != "gamma" {
		t.Fatalf("entry names = %v, want sorted alpha/beta/gamma", got)
	}
	info, err := entries[2].Info()
	if err != nil || info.Mode().Perm() != 0o700 {
		t.Fatalf("gamma info = %v, %v; want mode 0700", info, err)
	}
}

func TestFakeReadDirEntryMetadata(t *testing.T) {
	f := NewFake()
	f.Dirs["/parent/dir"] = true
	f.Files["/parent/file"] = []byte("hello")
	f.Modes["/parent/dir"] = 0o701
	f.Modes["/parent/file"] = 0o602

	entries, err := f.ReadDir("/parent")
	if err != nil || len(entries) != 2 {
		t.Fatalf("ReadDir = %v, %v; want two entries", entries, err)
	}
	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil {
			t.Fatalf("Info(%q): %v", entry.Name(), err)
		}
		switch entry.Name() {
		case "dir":
			if !entry.IsDir() || entry.Type()&os.ModeDir == 0 || info.Name() != "dir" || !info.IsDir() || info.Size() != 0 || info.Mode().Perm() != 0o701 {
				t.Fatalf("directory entry = name=%q dir=%v type=%v info=%#v", entry.Name(), entry.IsDir(), entry.Type(), info)
			}
		case "file":
			if entry.IsDir() || entry.Type() != 0 || info.Name() != "file" || info.IsDir() || info.Size() != 5 || info.Mode().Perm() != 0o602 {
				t.Fatalf("file entry = name=%q dir=%v type=%v info=%#v", entry.Name(), entry.IsDir(), entry.Type(), info)
			}
		default:
			t.Fatalf("unexpected entry %q", entry.Name())
		}
		if info.Sys() == nil {
			t.Fatalf("entry %q has no identity", entry.Name())
		}
	}
}

func TestFakeRenameRemoveAndChmodBranches(t *testing.T) {
	f := NewFake()
	f.Files["/old"] = []byte("data")
	f.Modes["/old"] = 0o640
	f.Symlinks["/destination"] = "/target"
	if err := f.Rename("/old", "/destination"); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	if f.Modes["/destination"] != 0o640 || f.Symlinks["/destination"] != "" {
		t.Fatalf("renamed destination state = modes=%v symlinks=%v", f.Modes, f.Symlinks)
	}

	f.Symlinks["/link"] = "/target"
	f.Dirs["/dir"] = true
	f.Modes["/dir"] = 0o755
	if err := f.Remove("/destination"); err != nil {
		t.Fatalf("Remove file: %v", err)
	}
	if err := f.Remove("/link"); err != nil {
		t.Fatalf("Remove symlink: %v", err)
	}
	if err := f.Remove("/dir"); err != nil {
		t.Fatalf("Remove directory: %v", err)
	}
	if _, err := f.Stat("/destination"); !os.IsNotExist(err) {
		t.Fatalf("removed file Stat error = %v, want not-exist", err)
	}
	if _, err := f.Stat("/dir"); !os.IsNotExist(err) {
		t.Fatalf("removed directory Stat error = %v, want not-exist", err)
	}
	_, err := f.Stat("/missing")
	requirePathError(t, err, "stat", "/missing", os.ErrNotExist)
	err = f.Chmod("/missing", 0o600)
	requirePathError(t, err, "chmod", "/missing", os.ErrNotExist)
	f.Errors["/blocked"] = errors.New("blocked")
	if err := f.Remove("/blocked"); err == nil {
		t.Fatal("injected Remove error was ignored")
	}
	if err := f.Chmod("/blocked", 0o600); err == nil {
		t.Fatal("injected Chmod error was ignored")
	}
	if err := f.Rename("/missing", "/other"); err != nil {
		requirePathError(t, err, "rename", "/missing", os.ErrNotExist)
	}
}

func TestFakeMetadataAndDirEntryMethods(t *testing.T) {
	first := fakeIdentity("same")
	second := fakeIdentity("same")
	if first != second || first.dev != 1 || first.ino == 0 || fakeIdentity("other") == first {
		t.Fatalf("fake identities = %#v, %#v; expected stable distinct identities", first, second)
	}
	withID := fakeFileInfo{data: fakeFileInfoData{name: "file", size: 3, mode: 0o644, id: fakeIdentity("file"), hasID: true}}
	if withID.Name() != "file" || withID.Size() != 3 || withID.IsDir() || withID.ModTime().IsZero() == false {
		t.Fatalf("file info metadata is unexpected: %#v", withID)
	}
	if withID.Sys() == nil {
		t.Fatal("file info with identity returned nil Sys")
	}
	withoutID := fakeFileInfo{data: fakeFileInfoData{name: "unknown"}}
	if withoutID.Sys() != nil {
		t.Fatal("file info without identity returned Sys")
	}
	symlink := fakeFileInfo{data: fakeFileInfoData{symlink: true}}
	if symlink.Mode()&os.ModeSymlink == 0 || symlink.IsDir() {
		t.Fatalf("symlink metadata = %v, dir=%v", symlink.Mode(), symlink.IsDir())
	}
	dir := fakeDirEntry{name: "dir", dir: true, id: fakeIdentity("dir"), hasID: true}
	if !dir.IsDir() || dir.Type()&os.ModeDir == 0 {
		t.Fatalf("directory entry metadata = dir=%v type=%v", dir.IsDir(), dir.Type())
	}
	info, err := dir.Info()
	if err != nil || !info.IsDir() {
		t.Fatalf("directory entry Info = %v, %v", info, err)
	}
	if info.Name() != "dir" || info.Size() != 0 || info.Mode().Perm() != 0 || info.Sys() == nil {
		t.Fatalf("directory entry Info metadata = name=%q size=%d mode=%o sys=%v", info.Name(), info.Size(), info.Mode().Perm(), info.Sys())
	}
	file := fakeDirEntry{name: "file"}
	if file.IsDir() || file.Type() != 0 {
		t.Fatalf("file entry metadata = dir=%v type=%v", file.IsDir(), file.Type())
	}
	if info, err := file.Info(); err != nil || info.Name() != "file" || info.Size() != 0 || info.Mode() != 0 || info.Sys() != nil {
		t.Fatalf("file entry Info = %v, %v", info, err)
	}
}

func TestOSFSDelegatesAllFilesystemOperations(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "file")
	child := filepath.Join(dir, "child")
	if err := (OSFS{}).MkdirAll(child, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := (OSFS{}).WriteFile(path, []byte("data"), 0o640); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if data, err := (OSFS{}).ReadFile(path); err != nil || string(data) != "data" {
		t.Fatalf("ReadFile = %q, %v", data, err)
	}
	if _, err := (OSFS{}).Stat(path); err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if _, err := (OSFS{}).Lstat(path); err != nil {
		t.Fatalf("Lstat: %v", err)
	}
	entries, err := (OSFS{}).ReadDir(dir)
	if err != nil || len(entries) < 2 {
		t.Fatalf("ReadDir = %d, %v", len(entries), err)
	}
	if err := (OSFS{}).Chmod(path, 0o600); err != nil {
		t.Fatalf("Chmod: %v", err)
	}
	renamed := filepath.Join(dir, "renamed")
	if err := (OSFS{}).Rename(path, renamed); err != nil {
		t.Fatalf("Rename: %v", err)
	}
	if err := (OSFS{}).Remove(renamed); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if err := (OSFS{}).Remove(renamed); !os.IsNotExist(err) {
		t.Fatalf("Remove missing = %v, want not-exist", err)
	}
	if err := (OSFS{}).Chmod(renamed, 0o600); !os.IsNotExist(err) {
		t.Fatalf("Chmod missing = %v, want not-exist", err)
	}
}

func requirePathError(t *testing.T, err error, op, path string, cause error) {
	t.Helper()
	if err == nil {
		t.Fatalf("error = nil, want %s %s error", op, path)
	}
	if !errors.Is(err, cause) {
		t.Fatalf("error = %v, want cause %v", err, cause)
	}
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) || pathErr.Op != op || pathErr.Path != path {
		t.Fatalf("error = %v, want PathError{Op:%q, Path:%q}", err, op, path)
	}
}

type atomicFailureFS struct {
	FS
	writeErr  error
	chmodErr  error
	renameErr error
	removeErr error
	removes   []string
}

func (f *atomicFailureFS) WriteFile(path string, data []byte, perm os.FileMode) error {
	if f.writeErr != nil {
		return f.writeErr
	}
	return f.FS.WriteFile(path, data, perm)
}

func (f *atomicFailureFS) Chmod(path string, mode os.FileMode) error {
	if f.chmodErr != nil {
		return f.chmodErr
	}
	return f.FS.Chmod(path, mode)
}

func (f *atomicFailureFS) Rename(oldpath, newpath string) error {
	if f.renameErr != nil {
		return f.renameErr
	}
	return f.FS.Rename(oldpath, newpath)
}

func (f *atomicFailureFS) Remove(path string) error {
	f.removes = append(f.removes, path)
	if f.removeErr != nil {
		return f.removeErr
	}
	return f.FS.Remove(path)
}

type snapshotlessFS struct{ FS }

type sequenceLstatResult struct {
	info os.FileInfo
	err  error
}

type sequenceAtomicFS struct {
	*Fake
	lstat       []sequenceLstatResult
	snapshot    regularFileSnapshot
	snapshotErr error
	writes      int
}

func (f *sequenceAtomicFS) Lstat(string) (os.FileInfo, error) {
	if len(f.lstat) == 0 {
		return nil, errors.New("unexpected Lstat")
	}
	result := f.lstat[0]
	f.lstat = f.lstat[1:]
	return result.info, result.err
}

func (f *sequenceAtomicFS) WriteFile(path string, data []byte, perm os.FileMode) error {
	f.writes++
	return f.Fake.WriteFile(path, data, perm)
}

func (f *sequenceAtomicFS) readRegularFileSnapshot(string) (regularFileSnapshot, error) {
	return f.snapshot, f.snapshotErr
}
