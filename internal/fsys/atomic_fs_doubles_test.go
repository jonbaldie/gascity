package fsys

import (
	"os"
)

func (f *identityChangingFS) MkdirAll(string, os.FileMode) error { return nil }

func (f *identityChangingFS) WriteFile(string, []byte, os.FileMode) error { return nil }

func (f *identityChangingFS) ReadFile(string) ([]byte, error) { return f.data, nil }

func (f *identityChangingFS) Stat(string) (os.FileInfo, error) {
	return identityFileInfo{mode: 0o755, id: fileIdentity{dev: 1, ino: 1}}, nil
}

func (f *identityChangingFS) Lstat(string) (os.FileInfo, error) {
	f.lstats++
	id := fileIdentity{dev: 1, ino: 1}
	if f.lstats > 1 {
		id = fileIdentity{dev: 1, ino: 2}
	}
	return identityFileInfo{mode: 0o755, id: id}, nil
}

func (f *identityChangingFS) ReadDir(string) ([]os.DirEntry, error) { return nil, nil }

func (f *identityChangingFS) Rename(string, string) error {
	f.renamed = true
	return nil
}

func (f *identityChangingFS) Remove(string) error { return nil }

func (f *identityChangingFS) Chmod(string, os.FileMode) error { return nil }

func (f *identityChangingFS) readRegularFileSnapshot(string) (regularFileSnapshot, error) {
	if f.snapshotErr != nil {
		return regularFileSnapshot{}, f.snapshotErr
	}
	return regularFileSnapshot{
		data:  f.data,
		id:    fileIdentity{dev: 1, ino: 1},
		hasID: true,
	}, nil
}

func (f *noIdentitySnapshotFS) MkdirAll(string, os.FileMode) error { return nil }

func (f *noIdentitySnapshotFS) WriteFile(string, []byte, os.FileMode) error { return nil }

func (f *noIdentitySnapshotFS) ReadFile(string) ([]byte, error) { return f.data, nil }

func (f *noIdentitySnapshotFS) Stat(string) (os.FileInfo, error) {
	return identityFileInfo{mode: 0o755, id: fileIdentity{dev: 1, ino: 1}}, nil
}

func (f *noIdentitySnapshotFS) Lstat(string) (os.FileInfo, error) {
	return identityFileInfo{mode: 0o755, id: fileIdentity{dev: 1, ino: 1}}, nil
}

func (f *noIdentitySnapshotFS) ReadDir(string) ([]os.DirEntry, error) { return nil, nil }

func (f *noIdentitySnapshotFS) Rename(string, string) error {
	f.renamed = true
	return nil
}

func (f *noIdentitySnapshotFS) Remove(string) error { return nil }

func (f *noIdentitySnapshotFS) Chmod(string, os.FileMode) error { return nil }

func (f *noIdentitySnapshotFS) readRegularFileSnapshot(string) (regularFileSnapshot, error) {
	if f.snapshotErr != nil {
		return regularFileSnapshot{}, f.snapshotErr
	}
	return regularFileSnapshot{data: f.data}, nil
}
