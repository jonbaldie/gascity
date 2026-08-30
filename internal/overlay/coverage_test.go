package overlay

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestMergeHookArrayIndexesNewEntriesByTheirActualPosition(t *testing.T) {
	base := []any{map[string]any{"matcher": "base"}}
	overlay := []any{
		map[string]any{"matcher": "new", "value": "first"},
		map[string]any{"matcher": "new", "value": "last"},
	}
	got := mergeHookArray(base, overlay)
	if len(got) != 2 {
		t.Fatalf("merged entries = %#v, want two entries", got)
	}
	if got[0].(map[string]any)["matcher"] != "base" || got[1].(map[string]any)["value"] != "last" {
		t.Fatalf("merged entries = %#v, want replacement at appended index", got)
	}
}

func TestMergeHooksMapReplacesNonArrayCategory(t *testing.T) {
	base := map[string]any{"Stop": []any{map[string]any{"matcher": "base"}}}
	overlay := map[string]any{"Stop": "disabled"}
	got := mergeHooksMap(base, overlay)
	if got["Stop"] != "disabled" {
		t.Fatalf("Stop category = %#v, want overlay value", got["Stop"])
	}
}

func TestMergeSettingsJSONPreservesWrappedParseErrorsAndNewline(t *testing.T) {
	for _, tc := range []struct {
		name string
		base []byte
		over []byte
	}{
		{name: "base", base: []byte("not json"), over: []byte(`{}`)},
		{name: "overlay", base: []byte(`{}`), over: []byte("not json")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := MergeSettingsJSON(tc.base, tc.over)
			if err == nil || errors.Unwrap(err) == nil {
				t.Fatalf("error = %v, want wrapped parse error", err)
			}
		})
	}
	out, err := MergeSettingsJSON([]byte(`{"ok":true}`), []byte(`{"value":1}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(out) == 0 || out[len(out)-1] != '\n' {
		t.Fatalf("merged JSON does not end with a newline: %q", out)
	}
}

func TestSkipPerProviderOverlayCoversPathBoundaries(t *testing.T) {
	sep := string(filepath.Separator)
	for _, tc := range []struct {
		path string
		want bool
	}{
		{PerProviderDir, true},
		{PerProviderDir + sep + "provider", true},
		{PerProviderDir + sep + "provider" + sep + "file", true},
		{PerProviderDir + sep, true},
		{"per-provideX", false},
		{"other" + sep + PerProviderDir + sep + "file", false},
		{"per-provide", false},
	} {
		if got := skipPerProviderOverlay(tc.path, false); got != tc.want {
			t.Errorf("skipPerProviderOverlay(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

func TestCopyDirAndProviderErrorsAreReturned(t *testing.T) {
	tmp := t.TempDir()
	file := filepath.Join(tmp, "file")
	if err := os.WriteFile(file, []byte("file"), 0o644); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	if err := CopyDir(file, filepath.Join(tmp, "dst"), &stderr); err == nil || !strings.Contains(err.Error(), "is not a directory") {
		t.Fatalf("CopyDir file error = %v", err)
	}
	if err := CopyDirForProvider(file, filepath.Join(tmp, "dst-provider"), "provider", &stderr); err == nil || !strings.Contains(err.Error(), "is not a directory") {
		t.Fatalf("CopyDirForProvider file error = %v", err)
	}
	if err := CopyDirForProvider(filepath.Join(file, "child"), filepath.Join(tmp, "dst-stat"), "provider", &stderr); err == nil || !strings.Contains(err.Error(), "overlay: stat") {
		t.Fatalf("CopyDirForProvider stat error = %v", err)
	}
}

func TestCopyDirReportsFileAndDirectoryFailures(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	if err := os.MkdirAll(filepath.Join(src, "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "nested", "file"), []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	dstParent := filepath.Join(tmp, "dst-parent")
	if err := os.WriteFile(dstParent, []byte("file"), 0o644); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	if err := CopyDir(src, dstParent, &stderr); err != nil {
		t.Fatalf("CopyDir should log individual errors and continue: %v", err)
	}
	if !strings.Contains(stderr.String(), "mkdir") {
		t.Fatalf("CopyDir stderr = %q, want mkdir failure", stderr.String())
	}

	fileSrc := filepath.Join(tmp, "file-src")
	if err := os.WriteFile(fileSrc, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	var fileErrs bytes.Buffer
	if err := CopyDir(filepath.Dir(fileSrc), dstParent, &fileErrs); err != nil {
		t.Fatalf("CopyDir root with file should continue: %v", err)
	}
	if fileErrs.Len() == 0 {
		t.Fatal("CopyDir should report a file copy failure")
	}
}

func TestCopyDirWithSkipReturnsCopyAndMkdirErrors(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src")
	if err := os.MkdirAll(filepath.Join(src, "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "nested", "file"), []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(tmp, "dst")
	if err := os.WriteFile(dst, []byte("file"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := CopyDirWithSkip(src, dst, nil, bytes.NewBuffer(nil)); err == nil || !strings.Contains(err.Error(), "mkdir") {
		t.Fatalf("CopyDirWithSkip mkdir error = %v", err)
	}

	fileSrc := filepath.Join(tmp, "file-src")
	if err := os.WriteFile(fileSrc, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	fileTree := filepath.Join(tmp, "file-tree")
	if err := os.MkdirAll(fileTree, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(fileSrc, filepath.Join(fileTree, "file")); err != nil {
		t.Fatal(err)
	}
	if err := CopyDirWithSkip(fileTree, dst, nil, bytes.NewBuffer(nil)); err == nil {
		t.Fatal("CopyDirWithSkip should return file copy error")
	}
}

func TestCopyProviderOverlayEmptyNameDoesNotCopy(t *testing.T) {
	src := t.TempDir()
	dst := t.TempDir()
	if err := os.MkdirAll(filepath.Join(src, PerProviderDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, PerProviderDir, "unexpected"), []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := copyProviderOverlay(src, dst, "", bytes.NewBuffer(nil)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dst, "unexpected")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("empty provider copied a file, stat err=%v", err)
	}
}

func TestCopyOrMergeFileHonorsNonMergeMode(t *testing.T) {
	tmp := t.TempDir()
	src := filepath.Join(tmp, "src.json")
	dst := filepath.Join(tmp, "dst.json")
	if err := os.WriteFile(src, []byte(`{"overlay":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, []byte(`{"base":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := copyOrMergeFile(src, dst, false); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if got["overlay"] != true {
		t.Fatalf("non-merge destination = %s", data)
	}
	if _, ok := got["base"]; ok {
		t.Fatalf("non-merge mode unexpectedly retained base: %s", data)
	}
}

func TestCopyFileReportsOpenAndCreateErrors(t *testing.T) {
	tmp := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmp, "parent"), []byte("file"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := copyFile(filepath.Join(tmp, "missing"), filepath.Join(tmp, "out")); err == nil || !strings.Contains(err.Error(), "opening") {
		t.Fatalf("missing source error = %v", err)
	}
	src := filepath.Join(tmp, "src")
	if err := os.WriteFile(src, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := copyFile(src, filepath.Join(tmp, "parent", "out")); err == nil || !strings.Contains(err.Error(), "creating") {
		t.Fatalf("destination create error = %v", err)
	}
}
