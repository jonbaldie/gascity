package config

import (
	"crypto/sha256"
	"fmt"
	"hash"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/gastownhall/gascity/internal/fsys"
	"github.com/gastownhall/gascity/internal/pathutil"
)

// Revision computes a deterministic bundle hash from all resolved config
// source files. This serves as a revision identifier — if the revision
// changes, the effective config may have changed and a reload is warranted.
//
// The hash covers the content of all source files listed in Provenance,
// plus pack directory contents for any rigs with packs (including
// plural pack lists and city-level packs).
func Revision(fs fsys.FS, prov *Provenance, cfg *City, cityRoot string) string {
	h := sha256.New()
	hashRevisionSources(h, fs, prov)
	hashRevisionRigPacks(h, fs, cfg, cityRoot)
	hashRevisionCityPacks(h, fs, cfg, cityRoot)
	hashRevisionLock(h, fs, cfg, cityRoot)
	hashRevisionResolvedPacks(h, fs, cfg)
	hashRevisionConventionPacks(h, fs, cityRoot)
	return fmt.Sprintf("%x", h.Sum(nil))
}

func hashRevisionSources(h hash.Hash, fs fsys.FS, prov *Provenance) {
	sources := make([]string, len(prov.Sources))
	copy(sources, prov.Sources)
	sort.Strings(sources)
	for _, path := range sources {
		data, err := fs.ReadFile(path)
		if err != nil {
			continue
		}
		writeRevisionBytes(h, path, data)
	}
}

func hashRevisionRigPacks(h hash.Hash, fs fsys.FS, cfg *City, cityRoot string) {
	for _, rig := range cfg.Rigs {
		for _, ref := range rig.Includes {
			topoDir, _ := resolvePackRef(ref, cityRoot, cityRoot)
			hashRevisionTree(h, "pack:"+rig.Name+":"+ref, fs, topoDir)
		}
	}
}

func hashRevisionCityPacks(h hash.Hash, fs fsys.FS, cfg *City, cityRoot string) {
	for _, ref := range cfg.Workspace.Includes {
		topoDir, _ := resolvePackRef(ref, cityRoot, cityRoot)
		hashRevisionTree(h, "city-pack:"+ref, fs, topoDir)
	}
}

func hashRevisionLock(h hash.Hash, fs fsys.FS, cfg *City, cityRoot string) {
	if tracksPackV2Imports(cfg) {
		lockPath := filepath.Join(cityRoot, "packs.lock")
		if data, err := fs.ReadFile(lockPath); err == nil {
			writeRevisionBytes(h, lockPath, data)
		}
	}
}

func hashRevisionResolvedPacks(h hash.Hash, fs fsys.FS, cfg *City) {
	for _, dir := range cfg.PackDirs {
		hashRevisionResolvedTree(h, "city-packdir:", "", fs, dir)
	}
	hashRevisionRigResolvedPacks(h, fs, cfg)
}

func hashRevisionRigResolvedPacks(h hash.Hash, fs fsys.FS, cfg *City) {
	rigPackDirNames := make([]string, 0, len(cfg.RigPackDirs))
	for name := range cfg.RigPackDirs {
		rigPackDirNames = append(rigPackDirNames, name)
	}
	sort.Strings(rigPackDirNames)
	for _, rigName := range rigPackDirNames {
		for _, dir := range cfg.RigPackDirs[rigName] {
			hashRevisionResolvedTree(h, "rig-packdir:", rigName, fs, dir)
		}
	}
}

func hashRevisionResolvedTree(h hash.Hash, prefix, name string, fs fsys.FS, dir string) {
	if strings.TrimSpace(dir) == "" {
		return
	}
	label := prefix + dir
	if name != "" {
		label = prefix + name + ":" + dir
	}
	hashRevisionTree(h, label, fs, dir)
}

func hashRevisionConventionPacks(h hash.Hash, fs fsys.FS, cityRoot string) {
	for _, dir := range existingConventionDiscoveryDirsFS(fs, cityRoot) {
		hashRevisionTree(h, "city-discovery:"+dir, fs, dir)
	}
}

func hashRevisionTree(h hash.Hash, label string, fs fsys.FS, dir string) {
	topoHash := PackContentHashRecursive(fs, dir)
	h.Write([]byte(label)) //nolint:errcheck // hash.Write never errors
	h.Write([]byte{0})     //nolint:errcheck // hash.Write never errors
	h.Write([]byte(topoHash))
	h.Write([]byte{0})
}

func writeRevisionBytes(h hash.Hash, label string, data []byte) {
	h.Write([]byte(label)) //nolint:errcheck // hash.Write never errors
	h.Write([]byte{0})     //nolint:errcheck // hash.Write never errors
	h.Write(data)          //nolint:errcheck // hash.Write never errors
	h.Write([]byte{0})     //nolint:errcheck // hash.Write never errors
}

// WatchTarget describes a filesystem path that should be watched for config
// changes and how much of its subtree participates in discovery.
type WatchTarget struct {
	Path                string
	Recursive           bool
	DiscoverConventions bool
}

// WatchTargets returns the set of paths that should be watched for config
// changes. Config source directories are shallow; city roots discover
// convention subdirectories; pack roots and convention roots are recursive.
func WatchTargets(prov *Provenance, cfg *City, cityRoot string) []WatchTarget {
	builder := newWatchTargetBuilder()
	builder.addSources(prov, cityRoot)
	builder.addRigIncludes(cfg, cityRoot)
	builder.addWorkspaceIncludes(cfg, cityRoot)
	builder.addPackDirs(cfg)
	builder.addRigPackDirs(cfg)
	builder.addConventionDirs(cityRoot)
	sort.Slice(builder.targets, func(i, j int) bool {
		return builder.targets[i].Path < builder.targets[j].Path
	})
	return builder.targets
}

type watchTargetBuilder struct {
	seen    map[string]int
	targets []WatchTarget
}

func newWatchTargetBuilder() *watchTargetBuilder {
	return &watchTargetBuilder{seen: make(map[string]int)}
}

func (b *watchTargetBuilder) add(path string, recursive, discoverConventions bool) {
	if path == "" {
		return
	}
	if idx, ok := b.seen[path]; ok {
		b.targets[idx].Recursive = b.targets[idx].Recursive || recursive
		b.targets[idx].DiscoverConventions = b.targets[idx].DiscoverConventions || discoverConventions
		return
	}
	b.seen[path] = len(b.targets)
	b.targets = append(b.targets, WatchTarget{
		Path:                path,
		Recursive:           recursive,
		DiscoverConventions: discoverConventions,
	})
}

func (b *watchTargetBuilder) addSources(prov *Provenance, cityRoot string) {
	if prov == nil {
		return
	}
	for _, src := range prov.Sources {
		dir := filepath.Dir(src)
		b.add(dir, false, pathutil.SamePath(dir, cityRoot))
	}
}

func (b *watchTargetBuilder) addRigIncludes(cfg *City, cityRoot string) {
	for _, rig := range cfg.Rigs {
		for _, ref := range rig.Includes {
			topoDir, ok := revisionPackDir(ref, cityRoot, cityRoot)
			if ok {
				b.add(topoDir, true, false)
			}
		}
	}
}

func (b *watchTargetBuilder) addWorkspaceIncludes(cfg *City, cityRoot string) {
	for _, ref := range cfg.Workspace.Includes {
		topoDir, ok := revisionPackDir(ref, cityRoot, cityRoot)
		if ok {
			b.add(topoDir, true, false)
		}
	}
}

func (b *watchTargetBuilder) addPackDirs(cfg *City) {
	for _, dir := range cfg.PackDirs {
		if strings.TrimSpace(dir) != "" {
			b.add(dir, true, false)
		}
	}
}

func (b *watchTargetBuilder) addRigPackDirs(cfg *City) {
	rigNames := make([]string, 0, len(cfg.RigPackDirs))
	for rigName := range cfg.RigPackDirs {
		rigNames = append(rigNames, rigName)
	}
	sort.Strings(rigNames)
	for _, rigName := range rigNames {
		for _, dir := range cfg.RigPackDirs[rigName] {
			if strings.TrimSpace(dir) != "" {
				b.add(dir, true, false)
			}
		}
	}
}

func (b *watchTargetBuilder) addConventionDirs(cityRoot string) {
	for _, dir := range existingConventionDiscoveryDirsOS(cityRoot) {
		b.add(dir, true, false)
	}
}

func revisionPackDir(ref, declDir, cityRoot string) (string, bool) {
	if strings.TrimSpace(ref) == "" {
		return "", false
	}
	dir, err := resolvePackRef(ref, declDir, cityRoot)
	if err != nil || strings.TrimSpace(dir) == "" {
		return "", false
	}
	return dir, true
}

// WatchDirs returns the deduplicated paths from WatchTargets.
func WatchDirs(prov *Provenance, cfg *City, cityRoot string) []string {
	targets := WatchTargets(prov, cfg, cityRoot)
	dirs := make([]string, len(targets))
	for i, target := range targets {
		dirs[i] = target.Path
	}
	return dirs
}

func tracksPackV2Imports(cfg *City) bool {
	if cfg == nil {
		return false
	}
	if len(cfg.Imports) > 0 || len(cfg.PackDirs) > 0 || len(cfg.RigPackDirs) > 0 {
		return true
	}
	for _, rig := range cfg.Rigs {
		if len(rig.Imports) > 0 {
			return true
		}
	}
	return false
}

var conventionDiscoveryDirNames = []string{"agents", "commands", "doctor", "formulas", "orders", "template-fragments", "skills", "mcp"}

// ConventionDiscoveryDirNames returns the fixed top-level directory names
// whose contents participate in convention-based pack discovery.
func ConventionDiscoveryDirNames() []string {
	return append([]string(nil), conventionDiscoveryDirNames...)
}

func existingConventionDiscoveryDirsFS(fs fsys.FS, cityRoot string) []string {
	var dirs []string
	for _, name := range conventionDiscoveryDirNames {
		dir := filepath.Join(cityRoot, name)
		if info, err := fs.Stat(dir); err == nil && info.IsDir() {
			dirs = append(dirs, dir)
		}
	}
	return dirs
}

func existingConventionDiscoveryDirsOS(cityRoot string) []string {
	var dirs []string
	for _, name := range conventionDiscoveryDirNames {
		dir := filepath.Join(cityRoot, name)
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			dirs = append(dirs, dir)
		}
	}
	return dirs
}
