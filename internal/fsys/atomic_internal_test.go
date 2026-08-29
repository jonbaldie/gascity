package fsys

import (
	"os"
	"testing"
	"time"
)

func TestWriteFileIfContentOrModeChangedAtomic_RewritesWhenIdentityChanges(t *testing.T) {
	fs := &identityChangingFS{data: []byte("#!/bin/sh\n")}

	if err := WriteFileIfContentOrModeChangedAtomic(fs, "/script.sh", fs.data, 0o755); err != nil {
		t.Fatalf("WriteFileIfContentOrModeChangedAtomic: %v", err)
	}

	if !fs.renamed {
		t.Fatalf("identity-changing file was not rewritten")
	}
}

func TestWriteFileIfChangedAtomic_RewritesWhenIdentityChanges(t *testing.T) {
	fs := &identityChangingFS{data: []byte("hello = true\n")}

	if err := WriteFileIfChangedAtomic(fs, "/config.toml", fs.data, 0o644); err != nil {
		t.Fatalf("WriteFileIfChangedAtomic: %v", err)
	}

	if !fs.renamed {
		t.Fatalf("identity-changing file was not rewritten")
	}
}

func TestWriteFileIfContentOrModeChangedAtomic_RewritesWithoutSnapshotIdentity(t *testing.T) {
	fs := &noIdentitySnapshotFS{data: []byte("#!/bin/sh\n")}

	if err := WriteFileIfContentOrModeChangedAtomic(fs, "/script.sh", fs.data, 0o755); err != nil {
		t.Fatalf("WriteFileIfContentOrModeChangedAtomic: %v", err)
	}

	if !fs.renamed {
		t.Fatalf("no-identity snapshot was not rewritten")
	}
}

func TestWriteFileIfChangedAtomic_RewritesWithoutSnapshotIdentity(t *testing.T) {
	fs := &noIdentitySnapshotFS{data: []byte("hello = true\n")}

	if err := WriteFileIfChangedAtomic(fs, "/config.toml", fs.data, 0o644); err != nil {
		t.Fatalf("WriteFileIfChangedAtomic: %v", err)
	}

	if !fs.renamed {
		t.Fatalf("no-identity snapshot was not rewritten")
	}
}

func TestFileIdentityFromSys_NormalizesSignedDeviceField(t *testing.T) {
	id, ok := fileIdentityFromSys(struct {
		Dev int32
		Ino uint64
	}{
		Dev: 7,
		Ino: 11,
	})
	if !ok {
		t.Fatalf("fileIdentityFromSys returned ok=false for signed Dev field")
	}

	want := fileIdentity{dev: 7, ino: 11}
	if id != want {
		t.Fatalf("fileIdentityFromSys = %#v, want %#v", id, want)
	}
}

func TestFileIdentityFromSys_NormalizesSignedDeviceFieldPointer(t *testing.T) {
	id, ok := fileIdentityFromSys(&struct {
		Dev int32
		Ino uint64
	}{
		Dev: 7,
		Ino: 11,
	})
	if !ok {
		t.Fatalf("fileIdentityFromSys returned ok=false for pointer-shaped signed Dev field")
	}

	want := fileIdentity{dev: 7, ino: 11}
	if id != want {
		t.Fatalf("fileIdentityFromSys = %#v, want %#v", id, want)
	}
}

func TestFileIdentityFromSys_PreservesNegativeSignedDeviceFieldBits(t *testing.T) {
	id, ok := fileIdentityFromSys(struct {
		Dev int32
		Ino uint64
	}{
		Dev: -1,
		Ino: 11,
	})
	if !ok {
		t.Fatalf("fileIdentityFromSys returned ok=false for negative signed Dev field")
	}

	dev := int32(-1)
	want := fileIdentity{dev: uint64(dev), ino: 11}
	if id != want {
		t.Fatalf("fileIdentityFromSys = %#v, want %#v", id, want)
	}
}

type identityChangingFS struct {
	data        []byte
	snapshotErr error
	renamed     bool
	lstats      int
}

type identityFileInfo struct {
	mode os.FileMode
	id   fileIdentity
}

func (i identityFileInfo) Name() string       { return "script.sh" }
func (i identityFileInfo) Size() int64        { return int64(len("#!/bin/sh\n")) }
func (i identityFileInfo) Mode() os.FileMode  { return i.mode }
func (i identityFileInfo) ModTime() time.Time { return time.Time{} }
func (i identityFileInfo) IsDir() bool        { return false }
func (i identityFileInfo) Sys() any           { return struct{ Dev, Ino uint64 }{i.id.dev, i.id.ino} }

var _ FS = (*identityChangingFS)(nil)

type noIdentitySnapshotFS struct {
	data        []byte
	snapshotErr error
	renamed     bool
}

var _ FS = (*noIdentitySnapshotFS)(nil)

var (
	_ = (*identityChangingFS).readRegularFileSnapshot
	_ = (*noIdentitySnapshotFS).readRegularFileSnapshot
)

func init() {
	var a identityChangingFS
	_ = a.snapshotErr
	_ = a.lstats
	var b noIdentitySnapshotFS
	_ = b.snapshotErr
}
