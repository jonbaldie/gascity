package beads

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"

	"github.com/gastownhall/gascity/internal/fsys"
)

// fileData is the on-disk JSON format for the bead store.
type fileData struct {
	Seq   int    `json:"seq"`
	Beads []Bead `json:"beads"`
	Deps  []Dep  `json:"deps,omitempty"`
}

type fileMutationOps struct {
	owner *FileStore
}

type fileMetadataOps struct {
	owner *FileStore
}

type fileQueryOps struct {
	owner *FileStore
}

type fileAdminOps struct {
	owner *FileStore
}

// FileStore is a file-backed Store implementation. It keeps a MemStore for
// all bead logic and adds JSON persistence — load on open, flush on every
// write. Fine for Tutorial 01 volumes.
type FileStore struct {
	fileMutationOps
	fileMetadataOps
	fileQueryOps
	fileAdminOps

	MemStore *MemStore
	fmu      sync.Mutex // guards mutate-then-save atomicity
	fs       fsys.FS
	path     string
	locker   Locker // cross-process file lock; nopLocker when unset
}

// OpenFileStore opens or creates a file-backed bead store at path. All file
// I/O goes through fs for testability. If the file exists, its contents are
// loaded into memory. If it doesn't exist, the store starts empty. Parent
// directories are created as needed.
func OpenFileStore(fs fsys.FS, path string) (*FileStore, error) {
	if err := fs.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("opening file store: %w", err)
	}

	locker := Locker(nopLocker{})
	if _, ok := fs.(fsys.OSFS); ok {
		locker = NewFileFlock(path + ".lock")
	}

	data, err := fs.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return newFileStore(NewMemStore(), fs, path, locker), nil
		}
		return nil, fmt.Errorf("opening file store: %w", err)
	}

	var fd fileData
	if err := json.Unmarshal(data, &fd); err != nil {
		return nil, fmt.Errorf("opening file store: %w", err)
	}
	return newFileStore(NewMemStoreFrom(fd.Seq, fd.Beads, fd.Deps), fs, path, locker), nil
}

func newFileStore(mem *MemStore, fs fsys.FS, path string, locker Locker) *FileStore {
	store := &FileStore{MemStore: mem, fs: fs, path: path, locker: locker}
	store.fileMutationOps.owner = store
	store.fileMetadataOps.owner = store
	store.fileQueryOps.owner = store
	store.fileAdminOps.owner = store
	return store
}

// SetLocker sets a cross-process Locker (typically a FileFlock). When set,
// every mutating operation acquires the lock and reloads from disk before
// writing — preventing ID collisions between the CLI and controller daemon.
func (o *fileAdminOps) SetLocker(l Locker) {
	o.owner.locker = l
}

// reloadFromDisk re-reads the store file and replaces the in-memory state.
// Must be called with fmu held. Used after acquiring a cross-process flock to
// pick up changes made by other processes since we last read.
func (fs *FileStore) reloadFromDisk() error {
	data, err := fs.fs.ReadFile(fs.path)
	if err != nil {
		if os.IsNotExist(err) {
			// File hasn't been created yet — keep current in-memory state.
			return nil
		}
		return fmt.Errorf("reloading file store: %w", err)
	}
	var fd fileData
	if err := json.Unmarshal(data, &fd); err != nil {
		return fmt.Errorf("reloading file store: %w", err)
	}
	restoreMemStore(fs.MemStore, fd.Seq, fd.Beads, fd.Deps)
	return nil
}

// Create delegates to MemStore.Create and flushes to disk.
// If the disk flush fails, the in-memory mutation is rolled back to keep
// the MemStore and file in sync.
func (o *fileMutationOps) Create(b Bead) (Bead, error) {
	fs := o.owner
	fs.fmu.Lock()
	defer fs.fmu.Unlock()
	if err := fs.locker.Lock(); err != nil {
		return Bead{}, err
	}
	defer fs.locker.Unlock() //nolint:errcheck // best-effort unlock
	if err := fs.reloadFromDisk(); err != nil {
		return Bead{}, err
	}
	snap := fs.snapshotLocked()
	result, err := fs.MemStore.Create(b)
	if err != nil {
		return Bead{}, err
	}
	if err := fs.save(); err != nil {
		restoreMemStore(fs.MemStore, snap.seq, snap.beads, snap.deps)
		return Bead{}, err
	}
	return result, nil
}

// Update delegates to MemStore.Update and flushes to disk.
// If the disk flush fails, the in-memory mutation is rolled back.
func (o *fileMutationOps) Update(id string, opts UpdateOpts) error {
	fs := o.owner
	fs.fmu.Lock()
	defer fs.fmu.Unlock()
	if err := fs.locker.Lock(); err != nil {
		return err
	}
	defer fs.locker.Unlock() //nolint:errcheck // best-effort unlock
	if err := fs.reloadFromDisk(); err != nil {
		return err
	}
	snap := fs.snapshotLocked()
	if err := fs.MemStore.Update(id, opts); err != nil {
		return err
	}
	if err := fs.save(); err != nil {
		restoreMemStore(fs.MemStore, snap.seq, snap.beads, snap.deps)
		return err
	}
	return nil
}

// Close delegates to MemStore.Close and flushes to disk.
// If the disk flush fails, the in-memory mutation is rolled back.
func (o *fileMutationOps) Close(id string) error {
	fs := o.owner
	fs.fmu.Lock()
	defer fs.fmu.Unlock()
	if err := fs.locker.Lock(); err != nil {
		return err
	}
	defer fs.locker.Unlock() //nolint:errcheck // best-effort unlock
	if err := fs.reloadFromDisk(); err != nil {
		return err
	}
	snap := fs.snapshotLocked()
	if err := fs.MemStore.Close(id); err != nil {
		return err
	}
	if err := fs.save(); err != nil {
		restoreMemStore(fs.MemStore, snap.seq, snap.beads, snap.deps)
		return err
	}
	return nil
}

// CloseAll closes multiple beads and sets metadata, then flushes once.
func (o *fileMutationOps) CloseAll(ids []string, metadata map[string]string) (int, error) {
	fs := o.owner
	fs.fmu.Lock()
	defer fs.fmu.Unlock()
	if err := fs.locker.Lock(); err != nil {
		return 0, err
	}
	defer fs.locker.Unlock() //nolint:errcheck // best-effort unlock
	if err := fs.reloadFromDisk(); err != nil {
		return 0, err
	}
	snap := fs.snapshotLocked()
	closed, err := fs.MemStore.CloseAll(ids, metadata)
	if err != nil {
		return 0, err
	}
	if closed > 0 {
		if err := fs.save(); err != nil {
			restoreMemStore(fs.MemStore, snap.seq, snap.beads, snap.deps)
			return 0, err
		}
	}
	return closed, nil
}

// SetMetadata delegates to MemStore.SetMetadata and flushes to disk.
// If the disk flush fails, the in-memory mutation is rolled back.
func (o *fileMetadataOps) SetMetadata(id, key, value string) error {
	fs := o.owner
	fs.fmu.Lock()
	defer fs.fmu.Unlock()
	if err := fs.locker.Lock(); err != nil {
		return err
	}
	defer fs.locker.Unlock() //nolint:errcheck // best-effort unlock
	if err := fs.reloadFromDisk(); err != nil {
		return err
	}
	snap := fs.snapshotLocked()
	if err := fs.MemStore.SetMetadata(id, key, value); err != nil {
		return err
	}
	if err := fs.save(); err != nil {
		restoreMemStore(fs.MemStore, snap.seq, snap.beads, snap.deps)
		return err
	}
	return nil
}

// SetMetadataBatch delegates to MemStore.SetMetadataBatch and flushes to disk.
// If the disk flush fails, the in-memory mutation is rolled back.
func (o *fileMetadataOps) SetMetadataBatch(id string, kvs map[string]string) error {
	fs := o.owner
	fs.fmu.Lock()
	defer fs.fmu.Unlock()
	if err := fs.locker.Lock(); err != nil {
		return err
	}
	defer fs.locker.Unlock() //nolint:errcheck // best-effort unlock
	if err := fs.reloadFromDisk(); err != nil {
		return err
	}
	snap := fs.snapshotLocked()
	if err := fs.MemStore.SetMetadataBatch(id, kvs); err != nil {
		return err
	}
	if err := fs.save(); err != nil {
		restoreMemStore(fs.MemStore, snap.seq, snap.beads, snap.deps)
		return err
	}
	return nil
}

// Delete delegates to MemStore.Delete and flushes to disk.
// If the disk flush fails, the in-memory mutation is rolled back.
func (o *fileMetadataOps) Delete(id string) error {
	fs := o.owner
	fs.fmu.Lock()
	defer fs.fmu.Unlock()
	if err := fs.locker.Lock(); err != nil {
		return err
	}
	defer fs.locker.Unlock() //nolint:errcheck // best-effort unlock
	if err := fs.reloadFromDisk(); err != nil {
		return err
	}
	snap := fs.snapshotLocked()
	if err := fs.MemStore.Delete(id); err != nil {
		return err
	}
	if err := fs.save(); err != nil {
		restoreMemStore(fs.MemStore, snap.seq, snap.beads, snap.deps)
		return err
	}
	return nil
}

// Get retrieves a bead by ID from the in-memory store.
func (o *fileQueryOps) Get(id string) (Bead, error) {
	return o.owner.MemStore.Get(id)
}

// List returns beads matching the query from the in-memory store.
func (o *fileQueryOps) List(query ListQuery) ([]Bead, error) {
	return o.owner.MemStore.List(query)
}

// ListOpen returns non-closed beads from the in-memory store.
func (o *fileQueryOps) ListOpen(status ...string) ([]Bead, error) {
	return o.owner.MemStore.ListOpen(status...)
}

// Ready returns actionable open beads from the in-memory store.
func (o *fileQueryOps) Ready() ([]Bead, error) {
	return o.owner.MemStore.Ready()
}

// Children returns child beads from the in-memory store.
func (o *fileQueryOps) Children(parentID string, opts ...QueryOpt) ([]Bead, error) {
	return o.owner.MemStore.Children(parentID, opts...)
}

// ListByLabel returns beads matching a label from the in-memory store.
func (o *fileQueryOps) ListByLabel(label string, limit int, opts ...QueryOpt) ([]Bead, error) {
	return o.owner.MemStore.ListByLabel(label, limit, opts...)
}

// ListByAssignee returns beads assigned to an agent from the in-memory store.
func (o *fileQueryOps) ListByAssignee(assignee, status string, limit int) ([]Bead, error) {
	return o.owner.MemStore.ListByAssignee(assignee, status, limit)
}

// ListByMetadata returns beads matching metadata from the in-memory store.
func (o *fileQueryOps) ListByMetadata(filters map[string]string, limit int, opts ...QueryOpt) ([]Bead, error) {
	return o.owner.MemStore.ListByMetadata(filters, limit, opts...)
}

// Ping checks that the store file is accessible.
func (o *fileQueryOps) Ping() error {
	fs := o.owner
	if err := fs.MemStore.Ping(); err != nil {
		return err
	}
	if _, err := fs.fs.ReadFile(fs.path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("pinging file store: %w", err)
	}
	return nil
}

// DepAdd delegates to MemStore.DepAdd and flushes to disk.
// If the disk flush fails, the in-memory mutation is rolled back.
func (o *fileMetadataOps) DepAdd(issueID, dependsOnID, depType string) error {
	fs := o.owner
	fs.fmu.Lock()
	defer fs.fmu.Unlock()
	if err := fs.locker.Lock(); err != nil {
		return err
	}
	defer fs.locker.Unlock() //nolint:errcheck // best-effort unlock
	if err := fs.reloadFromDisk(); err != nil {
		return err
	}
	snap := fs.snapshotLocked()
	if err := fs.MemStore.DepAdd(issueID, dependsOnID, depType); err != nil {
		return err
	}
	if err := fs.save(); err != nil {
		restoreMemStore(fs.MemStore, snap.seq, snap.beads, snap.deps)
		return err
	}
	return nil
}

// DepRemove delegates to MemStore.DepRemove and flushes to disk.
// If the disk flush fails, the in-memory mutation is rolled back.
func (o *fileMetadataOps) DepRemove(issueID, dependsOnID string) error {
	fs := o.owner
	fs.fmu.Lock()
	defer fs.fmu.Unlock()
	if err := fs.locker.Lock(); err != nil {
		return err
	}
	defer fs.locker.Unlock() //nolint:errcheck // best-effort unlock
	if err := fs.reloadFromDisk(); err != nil {
		return err
	}
	snap := fs.snapshotLocked()
	if err := fs.MemStore.DepRemove(issueID, dependsOnID); err != nil {
		return err
	}
	if err := fs.save(); err != nil {
		restoreMemStore(fs.MemStore, snap.seq, snap.beads, snap.deps)
		return err
	}
	return nil
}

// DepList returns dependencies from the in-memory store.
func (o *fileMetadataOps) DepList(id, direction string) ([]Dep, error) {
	return o.owner.MemStore.DepList(id, direction)
}

// memSnapshot holds a snapshot of MemStore state for rollback.
type memSnapshot struct {
	seq   int
	beads []Bead
	deps  []Dep
}

// snapshotLocked takes a snapshot of MemStore state for rollback.
// Must be called with fmu held.
func (fs *FileStore) snapshotLocked() memSnapshot {
	fs.MemStore.mu.Lock()
	seq, beads, deps := snapshotMemStore(fs.MemStore)
	fs.MemStore.mu.Unlock()
	return memSnapshot{seq: seq, beads: beads, deps: deps}
}

// save writes the full store state to disk atomically (temp file + rename).
// Called with fmu held, so snapshot under MemStore.mu then release before I/O.
func (fs *FileStore) save() error {
	fs.MemStore.mu.Lock()
	seq, beads, deps := snapshotMemStore(fs.MemStore)
	fs.MemStore.mu.Unlock()

	fd := fileData{Seq: seq, Beads: beads, Deps: deps}
	data, err := json.MarshalIndent(fd, "", "  ")
	if err != nil {
		return fmt.Errorf("saving file store: %w", err)
	}

	tmp := fs.path + ".tmp"
	if err := fs.fs.WriteFile(tmp, data, 0o644); err != nil {
		return fmt.Errorf("saving file store: %w", err)
	}
	if err := fs.fs.Rename(tmp, fs.path); err != nil {
		return fmt.Errorf("saving file store: %w", err)
	}
	return nil
}
