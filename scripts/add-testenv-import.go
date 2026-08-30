//go:build ignore

// add-testenv-import normalizes internal/testenv wiring across the repo. It
// writes a canonical untagged testenv_import_test.go into every real test
// directory, removes stale generated files from directories that no longer
// contain tests, and scrubs legacy direct imports from non-canonical test
// files. Idempotent.
//
// Usage: go run scripts/add-testenv-import.go
//
// See PR #746 for context — this script wires every test binary into the
// GC_* env scrub via a dedicated file that is always present in the default
// test build for that directory.
package main

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const (
	importPath = "github.com/gastownhall/gascity/internal/testenv"
	importFile = "testenv_import_test.go"
)

type dirInfo struct {
	packages      map[string]bool
	testFiles     []string
	canonicalFile string
}

type syncStats struct {
	written   int
	removed   int
	scrubbed  int
	unchanged int
}

func main() {
	log.SetFlags(0)
	if err := run(os.Stdout); err != nil {
		log.Fatal(err)
	}
}

func run(output io.Writer) error {
	root, err := repoRoot()
	if err != nil {
		return err
	}
	dirInfos, err := collectDirectories(root)
	if err != nil {
		return err
	}
	stats, err := syncDirectories(root, dirInfos, output)
	if err != nil {
		return err
	}
	fmt.Fprintf(output,
		"\n%d file(s) written, %d stale file(s) removed, %d legacy import(s) scrubbed, %d directory already up-to-date.\n",
		stats.written, stats.removed, stats.scrubbed, stats.unchanged,
	)
	return nil
}

func collectDirectories(root string) (map[string]*dirInfo, error) {
	dirInfos := map[string]*dirInfo{}
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		return collectTestFile(root, path, entry, walkErr, dirInfos)
	})
	return dirInfos, err
}

func collectTestFile(root, path string, entry fs.DirEntry, walkErr error, dirInfos map[string]*dirInfo) error {
	if walkErr != nil {
		return walkErr
	}
	if entry.IsDir() {
		return skipDirectory(entry.Name())
	}
	if !strings.HasSuffix(path, "_test.go") {
		return nil
	}
	rel, err := filepath.Rel(root, filepath.Dir(path))
	if err != nil {
		return err
	}
	if rel == "internal/testenv" {
		return nil
	}
	return recordTestFile(rel, path, dirInfos)
}

func skipDirectory(name string) error {
	if name == "vendor" || name == "node_modules" || name == ".git" {
		return filepath.SkipDir
	}
	return nil
}

func recordTestFile(rel, path string, dirInfos map[string]*dirInfo) error {
	f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.PackageClauseOnly)
	if err != nil {
		return fmt.Errorf("parse %s: %w", path, err)
	}
	info := dirInfos[rel]
	if info == nil {
		info = &dirInfo{packages: map[string]bool{}}
		dirInfos[rel] = info
	}
	if filepath.Base(path) == importFile {
		info.canonicalFile = path
		return nil
	}
	info.packages[f.Name.Name] = true
	info.testFiles = append(info.testFiles, path)
	return nil
}

func syncDirectories(root string, dirInfos map[string]*dirInfo, output io.Writer) (syncStats, error) {
	dirs := sortedDirectories(dirInfos)
	var total syncStats
	for _, dir := range dirs {
		stats, err := syncDirectory(root, dir, dirInfos[dir], output)
		if err != nil {
			return total, err
		}
		total.written += stats.written
		total.removed += stats.removed
		total.scrubbed += stats.scrubbed
		total.unchanged += stats.unchanged
	}
	return total, nil
}

func sortedDirectories(dirInfos map[string]*dirInfo) []string {
	dirs := make([]string, 0, len(dirInfos))
	for dir := range dirInfos {
		dirs = append(dirs, dir)
	}
	sort.Strings(dirs)
	return dirs
}

func syncDirectory(root, dir string, info *dirInfo, output io.Writer) (syncStats, error) {
	if len(info.testFiles) == 0 {
		return removeStaleFile(info.canonicalFile, output)
	}
	target := filepath.Join(root, dir, importFile)
	content, err := renderImportFile(preferredPackage(info.packages))
	if err != nil {
		return syncStats{}, err
	}
	written, current, err := syncImportFile(target, content, output)
	if err != nil {
		return syncStats{}, err
	}
	scrubbed, err := scrubTestFiles(info.testFiles, output)
	if err != nil {
		return syncStats{}, err
	}
	unchanged := 0
	if current && scrubbed == 0 {
		unchanged = 1
	}
	return syncStats{written: written, scrubbed: scrubbed, unchanged: unchanged}, nil
}

func removeStaleFile(path string, output io.Writer) (syncStats, error) {
	if path == "" {
		return syncStats{}, nil
	}
	if err := os.Remove(path); err != nil {
		return syncStats{}, err
	}
	fmt.Fprintf(output, "removed stale: %s\n", path)
	return syncStats{removed: 1}, nil
}

func syncImportFile(path string, content []byte, output io.Writer) (int, bool, error) {
	existing, err := os.ReadFile(path)
	if err == nil && bytes.Equal(existing, content) {
		return 0, true, nil
	}
	if err != nil && !os.IsNotExist(err) {
		return 0, false, err
	}
	if err := os.WriteFile(path, content, 0o644); err != nil {
		return 0, false, err
	}
	fmt.Fprintf(output, "wrote: %s\n", path)
	return 1, false, nil
}

func scrubTestFiles(paths []string, output io.Writer) (int, error) {
	scrubbed := 0
	for _, path := range paths {
		changed, err := scrubLegacyImport(path)
		if err != nil {
			return scrubbed, err
		}
		if changed {
			fmt.Fprintf(output, "scrubbed legacy import: %s\n", path)
			scrubbed++
		}
	}
	return scrubbed, nil
}

func preferredPackage(packages map[string]bool) string {
	names := make([]string, 0, len(packages))
	for pkg := range packages {
		names = append(names, pkg)
	}
	sort.Strings(names)
	for _, pkg := range names {
		if !strings.HasSuffix(pkg, "_test") {
			return pkg
		}
	}
	return names[0]
}

func renderImportFile(pkg string) ([]byte, error) {
	src := fmt.Sprintf(`// Code generated by go run scripts/add-testenv-import.go; DO NOT EDIT.

package %s

import _ %q
`, pkg, importPath)
	return format.Source([]byte(src))
}

func scrubLegacyImport(path string) (bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, data, parser.ParseComments)
	if err != nil {
		return false, err
	}

	changed := removeLegacyImports(file)
	if !changed {
		return false, nil
	}

	out, err := formatNode(fset, file)
	if err != nil {
		return false, err
	}
	if bytes.Equal(out, data) {
		return false, nil
	}
	if err := os.WriteFile(path, out, 0o644); err != nil {
		return false, err
	}
	return true, nil
}

func removeLegacyImports(file *ast.File) bool {
	changed := false
	decls := make([]ast.Decl, 0, len(file.Decls))
	imports := make([]*ast.ImportSpec, 0, len(file.Imports))
	for _, decl := range file.Decls {
		keptDecl, keptImports, removed := scrubImportDeclaration(decl)
		changed = changed || removed
		imports = append(imports, keptImports...)
		if keptDecl != nil {
			decls = append(decls, keptDecl)
		}
	}
	if changed {
		file.Decls = decls
		file.Imports = imports
	}
	return changed
}

func scrubImportDeclaration(decl ast.Decl) (ast.Decl, []*ast.ImportSpec, bool) {
	gen, ok := decl.(*ast.GenDecl)
	if !ok || gen.Tok != token.IMPORT {
		return decl, nil, false
	}
	specs := make([]ast.Spec, 0, len(gen.Specs))
	imports := make([]*ast.ImportSpec, 0, len(gen.Specs))
	removed := false
	for _, spec := range gen.Specs {
		imp := spec.(*ast.ImportSpec)
		if strings.Trim(imp.Path.Value, `"`) == importPath {
			removed = true
			continue
		}
		specs = append(specs, spec)
		imports = append(imports, imp)
	}
	if len(specs) == 0 {
		return nil, imports, removed
	}
	gen.Specs = specs
	return gen, imports, removed
}

func formatNode(fset *token.FileSet, file *ast.File) ([]byte, error) {
	var buf bytes.Buffer
	if err := format.Node(&buf, fset, file); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func repoRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("go.mod not found from cwd")
		}
		dir = parent
	}
}
