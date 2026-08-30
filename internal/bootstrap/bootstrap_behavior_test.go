package bootstrap

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/gastownhall/gascity/internal/config"
)

func TestBootstrapControlHelpers(t *testing.T) {
	t.Setenv("GC_BOOTSTRAP", " skip ")
	if bootstrapEnabled() {
		t.Fatal("bootstrapEnabled should reject skip, case-insensitively")
	}
	t.Setenv("GC_BOOTSTRAP", "enabled")
	if !bootstrapEnabled() {
		t.Fatal("bootstrapEnabled should allow enabled")
	}

	if got := resolveBootstrapHome("  "); got != "" {
		t.Fatalf("resolveBootstrapHome on test binary = %q, want empty", got)
	}
	if got := resolveBootstrapHome("/explicit"); got != "/explicit" {
		t.Fatalf("resolveBootstrapHome explicit = %q", got)
	}
	t.Setenv("GC_HOME", "/from-env")
	if got := defaultGCHome(); got != "/from-env" {
		t.Fatalf("defaultGCHome from GC_HOME = %q", got)
	}
	if got := resolveBootstrapHome("  "); got != "/from-env" {
		t.Fatalf("resolveBootstrapHome should use the configured default: %q", got)
	}
}

func TestRetireBootstrapImportsMatchesNormalizedSources(t *testing.T) {
	imports := map[string]implicitImport{
		"import":   {Source: "other/source", Version: "old"},
		"registry": {Source: "github.com/gastownhall/gc-registry", Version: "old"},
		"custom":   {Source: "github.com/example/custom"},
	}
	if !retireBootstrapImports(imports) {
		t.Fatal("retireBootstrapImports should report a change")
	}
	if _, ok := imports["import"]; !ok {
		t.Fatal("unmatched import was removed")
	}
	if _, ok := imports["registry"]; ok {
		t.Fatal("normalized retired registry was not removed")
	}
	if retireBootstrapImports(imports) {
		t.Fatal("second retirement pass should be unchanged")
	}
}

func TestBootstrapCollisionErrorFormatting(t *testing.T) {
	old := BootstrapPacks.v
	BootstrapPacks.Set([]Entry{{Name: "z"}, {Name: "a"}})
	t.Cleanup(func() { BootstrapPacks.Set(old) })
	if err := bootstrapCollisionError(nil); err != nil {
		t.Fatalf("nil imports: %v", err)
	}
	err := bootstrapCollisionError(map[string]config.Import{"z": {}, "a": {}})
	if err == nil || !strings.Contains(err.Error(), `"a", "z"`) {
		t.Fatalf("collision error = %v, want sorted names", err)
	}
	if got := CollidesWithBootstrapPack(map[string]config.Import{"z": {}, "a": {}}, []string{"z", "a"}); !reflect.DeepEqual(got, []string{"a", "z"}) {
		t.Fatalf("collisions = %v, want sorted names", got)
	}
}

func TestBootstrapDisabledDoesNotMaterialize(t *testing.T) {
	oldPacks := BootstrapPacks.v
	BootstrapPacks.Set([]Entry{{Name: "missing", Source: "github.com/example/missing", AssetDir: "missing"}})
	t.Cleanup(func() { BootstrapPacks.Set(oldPacks) })
	t.Setenv("GC_BOOTSTRAP", "skip")
	home := filepath.Join(t.TempDir(), "home")
	if err := EnsureBootstrapForCity(home, nil); err != nil {
		t.Fatalf("disabled bootstrap: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home, "cache")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("disabled bootstrap created cache, stat err=%v", err)
	}
}

func TestBootstrapAssetHelpers(t *testing.T) {
	originalAssets := bootstrapAssets
	bootstrapAssets = fstest.MapFS{
		"pack/pack.toml": &fstest.MapFile{Data: []byte("name = \"pack\"\n")},
		"pack/a.txt":     &fstest.MapFile{Data: []byte("a")},
		"pack/run.sh":    &fstest.MapFile{Data: []byte("#!/bin/sh\n")},
		"pack/tool.py":   &fstest.MapFile{Data: []byte("print(1)\n")},
	}
	t.Cleanup(func() { bootstrapAssets = originalAssets })

	paths, err := collectAssetFiles("pack")
	if err != nil {
		t.Fatalf("collectAssetFiles: %v", err)
	}
	if want := []string{"a.txt", "pack.toml", "run.sh", "tool.py"}; !reflect.DeepEqual(paths, want) {
		t.Fatalf("asset paths = %v, want %v", paths, want)
	}
	if _, err := collectAssetFiles(""); err == nil {
		t.Fatal("empty asset root should fail")
	}
	if _, err := collectAssetFiles("missing"); err == nil {
		t.Fatal("missing asset root should fail")
	}
	bootstrapAssets = fstest.MapFS{"pack/readme.txt": &fstest.MapFile{Data: []byte("readme")}}
	if _, err := collectAssetFiles("pack"); err == nil || !strings.Contains(err.Error(), "missing pack.toml") {
		t.Fatalf("missing manifest error = %v", err)
	}
	bootstrapAssets = originalAssets

	if got := assetRel("pack", "pack"); got != "." {
		t.Fatalf("assetRel root = %q", got)
	}
	if got := assetRel("pack", "pack/a.txt"); got != "a.txt" {
		t.Fatalf("assetRel child = %q", got)
	}
	for _, suffix := range []string{"run.sh", "tool.py", "tool.bash"} {
		if !isExecutableScriptAsset(suffix) {
			t.Errorf("%s should be executable", suffix)
		}
	}
	if isExecutableScriptAsset("readme.txt") {
		t.Error("readme should not be executable")
	}
	if !containsString(paths, "pack.toml") || containsString(paths, "missing") {
		t.Error("containsString returned an unexpected result")
	}
}

func TestBootstrapPackRevisionIsStableAndContentSensitive(t *testing.T) {
	oldAssets := bootstrapAssets
	bootstrapAssets = fstest.MapFS{
		"pack/pack.toml": &fstest.MapFile{Data: []byte("one")},
		"pack/data.txt":  &fstest.MapFile{Data: []byte("two")},
	}
	t.Cleanup(func() { bootstrapAssets = oldAssets })

	got, err := bootstrapPackRevision(Entry{AssetDir: "pack"})
	if err != nil {
		t.Fatalf("bootstrapPackRevision: %v", err)
	}
	h := sha256.New()
	for _, part := range []string{"data.txt", "pack.toml"} {
		h.Write([]byte(part))
		h.Write([]byte{0})
		data, _ := fs.ReadFile(bootstrapAssets, "pack/"+part)
		h.Write(data)
		h.Write([]byte{0})
	}
	want := hex.EncodeToString(h.Sum(nil))
	if got != want {
		t.Fatalf("revision = %q, want %q", got, want)
	}
	if got2, _ := bootstrapPackRevision(Entry{AssetDir: "pack"}); got2 != got {
		t.Fatalf("revision changed between identical calls: %q vs %q", got, got2)
	}
	bootstrapAssets = fstest.MapFS{
		"pack/pack.toml": &fstest.MapFile{Data: []byte("changed")},
		"pack/data.txt":  &fstest.MapFile{Data: []byte("two")},
	}
	if changed, _ := bootstrapPackRevision(Entry{AssetDir: "pack"}); changed == got {
		t.Fatal("revision did not change after asset content changed")
	}
}

func TestCopyEmbeddedTreeAndMaterializePack(t *testing.T) {
	oldAssets := bootstrapAssets
	bootstrapAssets = fstest.MapFS{
		"pack/pack.toml":   &fstest.MapFile{Data: []byte("pack")},
		"pack/run.sh":      &fstest.MapFile{Data: []byte("run")},
		"pack/tool.py":     &fstest.MapFile{Data: []byte("tool")},
		"pack/readme":      &fstest.MapFile{Data: []byte("readme")},
		"pack/nested/file": &fstest.MapFile{Data: []byte("nested")},
	}
	t.Cleanup(func() { bootstrapAssets = oldAssets })

	dst := t.TempDir()
	if err := copyEmbeddedTree("pack", dst); err != nil {
		t.Fatalf("copyEmbeddedTree: %v", err)
	}
	for _, name := range []string{"pack.toml", "run.sh", "tool.py", "readme", filepath.Join("nested", "file")} {
		if _, err := os.Stat(filepath.Join(dst, name)); err != nil {
			t.Fatalf("copied %s: %v", name, err)
		}
	}
	if mode := fileMode(t, filepath.Join(dst, "run.sh")); mode != 0o755 {
		t.Errorf("run.sh mode = %o, want 755", mode)
	}
	if mode := fileMode(t, filepath.Join(dst, "readme")); mode != 0o644 {
		t.Errorf("readme mode = %o, want 644", mode)
	}

	cache := filepath.Join(t.TempDir(), "cache", "pack")
	if err := os.MkdirAll(filepath.Dir(cache), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := materializeBootstrapPack(cache, Entry{AssetDir: "pack"}); err != nil {
		t.Fatalf("materializeBootstrapPack: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cache, "pack.toml")); err != nil {
		t.Fatalf("materialized manifest: %v", err)
	}
	if err := materializeBootstrapCache(cache, Entry{AssetDir: "pack"}); err != nil {
		t.Fatalf("existing materialized cache should be a no-op: %v", err)
	}
	if err := materializeBootstrapPack(filepath.Join(t.TempDir(), "bad"), Entry{AssetDir: "missing"}); err == nil || strings.Contains(err.Error(), "missing pack.toml") {
		t.Fatal("missing embedded tree should fail")
	}

	bootstrapAssets = fstest.MapFS{"pack/readme": &fstest.MapFile{Data: []byte("no manifest")}}
	if err := materializeBootstrapPack(filepath.Join(t.TempDir(), "bad-manifest"), Entry{AssetDir: "pack"}); err == nil || !strings.Contains(err.Error(), "missing pack.toml") {
		t.Fatalf("missing manifest materialization error = %v", err)
	}
	bootstrapAssets = fstest.MapFS{
		"pack/pack.toml":   &fstest.MapFile{Data: []byte("pack")},
		"pack/run.sh":      &fstest.MapFile{Data: []byte("run")},
		"pack/tool.py":     &fstest.MapFile{Data: []byte("tool")},
		"pack/readme":      &fstest.MapFile{Data: []byte("readme")},
		"pack/nested/file": &fstest.MapFile{Data: []byte("nested")},
	}

	parent := t.TempDir()
	cacheWithContent := filepath.Join(parent, "cache")
	if err := os.MkdirAll(cacheWithContent, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cacheWithContent, "existing"), []byte("existing"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := materializeBootstrapPack(cacheWithContent, Entry{AssetDir: "pack"}); err == nil || !strings.Contains(err.Error(), "moving bootstrap pack into cache") {
		t.Fatalf("rename over a non-empty cache should fail: %v", err)
	}

	stageParent := t.TempDir()
	parentFile := filepath.Join(stageParent, "parent")
	if err := os.WriteFile(parentFile, []byte("file"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := materializeBootstrapPack(filepath.Join(parentFile, "cache"), Entry{AssetDir: "pack"}); err == nil || !strings.Contains(err.Error(), "creating bootstrap stage dir") {
		t.Fatalf("stage directory error = %v", err)
	}
}

func TestMaterializeBootstrapCacheBehavior(t *testing.T) {
	oldAssets := bootstrapAssets
	bootstrapAssets = fstest.MapFS{"pack/pack.toml": &fstest.MapFile{Data: []byte("pack")}}
	t.Cleanup(func() { bootstrapAssets = oldAssets })

	existing := t.TempDir()
	if err := os.WriteFile(filepath.Join(existing, "pack.toml"), []byte("existing"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := materializeBootstrapCache(existing, Entry{AssetDir: "missing"}); err != nil {
		t.Fatalf("existing cache should not read missing assets: %v", err)
	}

	missing := filepath.Join(t.TempDir(), "nested", "cache")
	if err := os.MkdirAll(filepath.Dir(missing), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := materializeBootstrapCache(missing, Entry{AssetDir: "pack"}); err != nil {
		t.Fatalf("missing cache materialization: %v", err)
	}
	if _, err := os.Stat(filepath.Join(missing, "pack.toml")); err != nil {
		t.Fatalf("materialized cache manifest: %v", err)
	}
}

func TestMaterializeBootstrapEntryAndPacks(t *testing.T) {
	oldAssets := bootstrapAssets
	bootstrapAssets = fstest.MapFS{"pack/pack.toml": &fstest.MapFile{Data: []byte("pack")}}
	t.Cleanup(func() { bootstrapAssets = oldAssets })

	entry := Entry{Name: "pack", Source: "github.com/example/pack", Version: "1.0.0", AssetDir: "pack"}
	gcHome := t.TempDir()
	imports := map[string]implicitImport{}
	changed, err := materializeBootstrapEntry(gcHome, filepath.Join(gcHome, "cache", "repos"), imports, entry)
	if err != nil || !changed {
		t.Fatalf("first materialize entry changed=%v err=%v", changed, err)
	}
	if imports["pack"].Source != entry.Source || imports["pack"].Version != entry.Version || imports["pack"].Commit == "" {
		t.Fatalf("materialized import = %#v", imports["pack"])
	}
	changed, err = materializeBootstrapEntry(gcHome, filepath.Join(gcHome, "cache", "repos"), imports, entry)
	if err != nil || changed {
		t.Fatalf("second materialize entry changed=%v err=%v", changed, err)
	}

	oldPacks := BootstrapPacks.v
	BootstrapPacks.Set([]Entry{entry})
	t.Cleanup(func() { BootstrapPacks.Set(oldPacks) })
	updated, err := materializeBootstrapPacks(gcHome, imports)
	if err != nil || updated {
		t.Fatalf("materializeBootstrapPacks after entry changed=%v err=%v", updated, err)
	}
	oldHome := filepath.Join(t.TempDir(), "home-file")
	if err := os.WriteFile(oldHome, []byte("file"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := materializeBootstrapPacks(oldHome, imports); err == nil {
		t.Fatal("file gc home should fail cache root creation")
	} else if !strings.Contains(err.Error(), "creating bootstrap cache root") {
		t.Fatalf("cache root error = %v", err)
	}
	badRoot := filepath.Join(t.TempDir(), "cache-root")
	if err := os.WriteFile(badRoot, []byte("file"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := materializeBootstrapEntry(gcHome, badRoot, imports, entry); err == nil {
		t.Fatal("invalid cache root should fail materialization")
	}
	BootstrapPacks.Set([]Entry{{Name: "bad", Source: entry.Source, AssetDir: "missing"}})
	if _, err := materializeBootstrapPacks(t.TempDir(), imports); err == nil || !strings.Contains(err.Error(), "reading embedded bootstrap pack") {
		t.Fatalf("invalid bootstrap entry error = %v", err)
	}
	BootstrapPacks.Set(nil)
	emptyHome := t.TempDir()
	updated, err = materializeBootstrapPacks(emptyHome, imports)
	if err != nil || updated {
		t.Fatalf("empty bootstrap packs changed=%v err=%v", updated, err)
	}
	if _, err := os.Stat(filepath.Join(emptyHome, "cache")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("empty bootstrap packs created cache, stat err=%v", err)
	}
}

func TestReadWriteAndRenderImplicitFiles(t *testing.T) {
	missing, err := readImplicitFile(filepath.Join(t.TempDir(), "missing.toml"))
	if err != nil || missing == nil {
		t.Fatalf("missing implicit file = %#v, err=%v", missing, err)
	}

	path := filepath.Join(t.TempDir(), "nested", "implicit-import.toml")
	imports := map[string]implicitImport{
		"z": {Source: "z", Version: "1", Commit: "zrev"},
		"a": {Source: "a"},
	}
	if err := writeImplicitFile(path, imports); err != nil {
		t.Fatalf("writeImplicitFile: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	if strings.Index(text, `[imports."a"]`) > strings.Index(text, `[imports."z"]`) || !strings.Contains(text, `version = "1"`) || !strings.Contains(text, `commit = "zrev"`) {
		t.Fatalf("rendered implicit file = %s", text)
	}
	wantText := "schema = 1\n\n[imports.\"a\"]\nsource = \"a\"\n\n[imports.\"z\"]\nsource = \"z\"\nversion = \"1\"\ncommit = \"zrev\"\n"
	if text != wantText {
		t.Fatalf("rendered implicit file = %q, want %q", text, wantText)
	}
	decoded, err := readImplicitFile(path)
	if err != nil || !reflect.DeepEqual(decoded, imports) {
		t.Fatalf("decoded imports = %#v, err=%v; want %#v", decoded, err, imports)
	}

	for name, contents := range map[string]string{
		"bad.toml":    "[imports\n",
		"schema.toml": "schema = 99\n",
		"nil.toml":    "schema = 1\n",
	} {
		file := filepath.Join(t.TempDir(), name)
		if err := os.WriteFile(file, []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
		got, err := readImplicitFile(file)
		if name == "nil.toml" {
			if err != nil || got == nil {
				t.Fatalf("nil imports = %#v, err=%v", got, err)
			}
		} else if err == nil || got != nil {
			t.Fatalf("%s result = %#v, err=%v", name, got, err)
		}
	}
	noSchema := filepath.Join(t.TempDir(), "no-schema.toml")
	if err := os.WriteFile(noSchema, []byte("[imports.\"x\"]\nsource = \"x\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := readImplicitFile(noSchema); err != nil || got["x"].Source != "x" {
		t.Fatalf("schema-less implicit file = %#v, err=%v", got, err)
	}
	directory := t.TempDir()
	if _, err := readImplicitFile(directory); err == nil || !strings.Contains(err.Error(), "reading implicit-import.toml") {
		t.Fatalf("directory read error = %v", err)
	} else {
		var pathErr *os.PathError
		if !errors.As(err, &pathErr) {
			t.Fatalf("directory read error did not preserve path error: %v", err)
		}
	}

	parentFile := filepath.Join(t.TempDir(), "parent")
	if err := os.WriteFile(parentFile, []byte("file"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeImplicitFile(filepath.Join(parentFile, "child.toml"), nil); err == nil {
		t.Fatal("writeImplicitFile under a file should fail")
	} else if !strings.Contains(err.Error(), "creating implicit-import dir") {
		t.Fatalf("write directory error = %v", err)
	} else {
		var pathErr *os.PathError
		if !errors.As(err, &pathErr) {
			t.Fatalf("write directory error did not preserve path error: %v", err)
		}
	}
	existingDir := filepath.Join(t.TempDir(), "implicit-import.toml")
	if err := os.Mkdir(existingDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeImplicitFile(existingDir, nil); err == nil || !strings.Contains(err.Error(), "replacing implicit-import.toml") {
		t.Fatalf("replace directory error = %v", err)
	}
	if got := renderImplicitImports(nil); got != "schema = 1\n" {
		t.Fatalf("empty render = %q", got)
	}
}

func TestEnsureBootstrapDisabledAndFileErrors(t *testing.T) {
	t.Setenv("GC_BOOTSTRAP", "skip")
	home := filepath.Join(t.TempDir(), "new-home")
	if err := EnsureBootstrapForCity(home, nil); err != nil {
		t.Fatalf("disabled bootstrap: %v", err)
	}
	if _, err := os.Stat(home); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("disabled bootstrap created home, stat err=%v", err)
	}

	t.Setenv("GC_BOOTSTRAP", "")
	gcHomeFromEnv := filepath.Join(t.TempDir(), "gc-home")
	if err := os.MkdirAll(gcHomeFromEnv, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gcHomeFromEnv, "implicit-import.toml"), []byte("[imports\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GC_HOME", gcHomeFromEnv)
	if err := EnsureBootstrap(""); err == nil || !strings.Contains(err.Error(), "parsing implicit-import.toml") {
		t.Fatalf("GC_HOME resolution error = %v", err)
	}
	fileHome := filepath.Join(t.TempDir(), "home-file")
	if err := os.WriteFile(fileHome, []byte("file"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := EnsureBootstrap(fileHome); err == nil {
		t.Fatal("file home should return read error")
	}
	if err := EnsureBootstrapForCity(filepath.Join(t.TempDir(), "home"), nil); err != nil {
		t.Fatalf("empty bootstrap set: %v", err)
	}
}

func TestHookNilAndSet(t *testing.T) {
	var nilHook *hook[string]
	if got := nilHook.Get(); got != "" {
		t.Fatalf("nil hook Get = %q", got)
	}
	nilHook.Set("ignored")
	h := newHook("old")
	if got := h.Get(); got != "old" {
		t.Fatalf("newHook Get = %q", got)
	}
	h.set("new")
	if got := h.get(); got != "new" {
		t.Fatalf("hook set/get = %q", got)
	}
}

func TestPackNamesPreservesEntryOrder(t *testing.T) {
	old := BootstrapPacks.v
	BootstrapPacks.Set([]Entry{{Name: "z"}, {Name: "a"}})
	t.Cleanup(func() { BootstrapPacks.Set(old) })
	if got := PackNames(); !reflect.DeepEqual(got, []string{"z", "a"}) {
		t.Fatalf("PackNames = %v", got)
	}
	copyOfNames := PackNames()
	copyOfNames[0] = "changed"
	if reflect.DeepEqual(copyOfNames, PackNames()) || !reflect.DeepEqual(PackNames(), []string{"z", "a"}) {
		t.Fatal("PackNames should return a fresh slice")
	}
}

func fileMode(t *testing.T, path string) os.FileMode {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode().Perm()
}
