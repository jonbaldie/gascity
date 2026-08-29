package beads

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
)

type memMutationOps struct {
	owner *MemStore
}

type memQueryOps struct {
	owner *MemStore
}

type memDependencyOps struct {
	owner *MemStore
}

// MemStore is an in-memory Store implementation backed by a slice. It is
// exported for use as a test double in cross-package tests. It is safe for
// concurrent use.
type MemStore struct {
	memMutationOps
	memQueryOps
	memDependencyOps

	mu    sync.Mutex
	beads []Bead
	deps  []Dep
	seq   int
}

// NewMemStore returns a new empty MemStore.
func NewMemStore() *MemStore {
	return newMemStore(0, nil, nil)
}

// NewMemStoreFrom returns a MemStore seeded with existing beads, deps, and
// sequence counter. Used by FileStore to restore state from disk.
func NewMemStoreFrom(seq int, existing []Bead, deps []Dep) *MemStore {
	b := make([]Bead, len(existing))
	copy(b, existing)
	d := make([]Dep, len(deps))
	copy(d, deps)
	return newMemStore(seq, b, d)
}

func newMemStore(seq int, beads []Bead, deps []Dep) *MemStore {
	m := &MemStore{seq: seq, beads: beads, deps: deps}
	m.memMutationOps.owner = m
	m.memQueryOps.owner = m
	m.memDependencyOps.owner = m
	return m
}

// restoreMemStore replaces the in-memory state with the given snapshot.
// Callers use it while coordinating FileStore persistence.
func restoreMemStore(m *MemStore, seq int, beads []Bead, deps []Dep) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.seq = seq
	m.beads = beads
	m.deps = deps
}

// snapshotMemStore returns the current sequence counter, a deep copy of all
// beads, and a copy of all deps. Caller must hold m.mu.
func snapshotMemStore(m *MemStore) (int, []Bead, []Dep) {
	b := make([]Bead, len(m.beads))
	for i, bead := range m.beads {
		b[i] = cloneBead(bead)
	}
	d := make([]Dep, len(m.deps))
	copy(d, m.deps)
	return m.seq, b, d
}

// cloneBead returns a deep copy of a bead, cloning reference fields
// (Metadata, Labels, Needs) to prevent shared-state races between callers
// and the store.
func cloneBead(b Bead) Bead {
	b.Priority = cloneIntPtr(b.Priority)
	b.Metadata = maps.Clone(b.Metadata)
	b.Labels = slices.Clone(b.Labels)
	b.Needs = slices.Clone(b.Needs)
	b.Dependencies = slices.Clone(b.Dependencies)
	return b
}

// Create persists a new bead in memory with a sequential ID.
func (o *memMutationOps) Create(b Bead) (Bead, error) {
	m := o.owner
	m.mu.Lock()
	defer m.mu.Unlock()

	m.seq++
	b.ID = fmt.Sprintf("gc-%d", m.seq)
	b.Status = "open"
	if b.Type == "" {
		b.Type = "task"
	}
	b.CreatedAt = time.Now()

	stored := cloneBead(b)
	m.beads = append(m.beads, stored)
	for _, need := range stored.Needs {
		depType := "blocks"
		dependsOnID := need
		if strings.Contains(need, ":") {
			parts := strings.SplitN(need, ":", 2)
			if parts[0] != "" && parts[1] != "" {
				depType = parts[0]
				dependsOnID = parts[1]
			}
		}
		m.deps = append(m.deps, Dep{
			IssueID:     stored.ID,
			DependsOnID: dependsOnID,
			Type:        depType,
		})
	}
	return cloneBead(stored), nil
}

// Update modifies fields of an existing bead. Only non-nil fields in opts
// are applied. Returns a wrapped ErrNotFound if the ID does not exist.
func (o *memMutationOps) Update(id string, opts UpdateOpts) error {
	m := o.owner
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.beads {
		if m.beads[i].ID == id {
			applyUpdate(&m.beads[i], opts)
			return nil
		}
	}
	return fmt.Errorf("updating bead %q: %w", id, ErrNotFound)
}

func applyUpdate(bead *Bead, opts UpdateOpts) {
	applyUpdateFields(bead, opts)
	applyUpdateMetadata(bead, opts)
	applyUpdateLabels(bead, opts)
}

func applyUpdateFields(bead *Bead, opts UpdateOpts) {
	if opts.Title != nil {
		bead.Title = *opts.Title
	}
	if opts.Status != nil {
		bead.Status = *opts.Status
	}
	if opts.Description != nil {
		bead.Description = *opts.Description
	}
	if opts.Priority != nil {
		bead.Priority = cloneIntPtr(opts.Priority)
	}
	if opts.ParentID != nil {
		bead.ParentID = *opts.ParentID
	}
	if opts.Assignee != nil {
		bead.Assignee = *opts.Assignee
	}
	if opts.Type != nil {
		bead.Type = *opts.Type
	}
}

func applyUpdateMetadata(bead *Bead, opts UpdateOpts) {
	if len(opts.Metadata) == 0 {
		return
	}
	if bead.Metadata == nil {
		bead.Metadata = make(map[string]string, len(opts.Metadata))
	}
	for k, v := range opts.Metadata {
		bead.Metadata[k] = v
	}
}

func applyUpdateLabels(bead *Bead, opts UpdateOpts) {
	if len(opts.Labels) > 0 {
		bead.Labels = append(bead.Labels, opts.Labels...)
	}
	if len(opts.RemoveLabels) > 0 {
		bead.Labels = removeLabels(bead.Labels, opts.RemoveLabels)
	}
}

func removeLabels(labels, removeLabels []string) []string {
	remove := make(map[string]bool, len(removeLabels))
	for _, label := range removeLabels {
		remove[label] = true
	}
	filtered := labels[:0]
	for _, label := range labels {
		if !remove[label] {
			filtered = append(filtered, label)
		}
	}
	return filtered
}

// Close sets a bead's status to "closed". Returns a wrapped ErrNotFound if
// the ID does not exist. Closing an already-closed bead is a no-op.
func (o *memMutationOps) Close(id string) error {
	m := o.owner
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.beads {
		if m.beads[i].ID == id {
			m.beads[i].Status = "closed"
			return nil
		}
	}
	return fmt.Errorf("closing bead %q: %w", id, ErrNotFound)
}

// CloseAll closes multiple beads in a single batch and sets metadata on each.
func (o *memMutationOps) CloseAll(ids []string, metadata map[string]string) (int, error) {
	m := o.owner
	m.mu.Lock()
	defer m.mu.Unlock()
	idSet := make(map[string]bool, len(ids))
	for _, id := range ids {
		idSet[id] = true
	}
	closed := 0
	for i := range m.beads {
		if !idSet[m.beads[i].ID] || m.beads[i].Status == "closed" {
			continue
		}
		m.beads[i].Status = "closed"
		if m.beads[i].Metadata == nil {
			m.beads[i].Metadata = make(map[string]string, len(metadata))
		}
		for k, v := range metadata {
			m.beads[i].Metadata[k] = v
		}
		closed++
	}
	return closed, nil
}

// List returns beads matching the query.
func (o *memQueryOps) List(query ListQuery) ([]Bead, error) {
	m := o.owner
	m.mu.Lock()
	defer m.mu.Unlock()
	if !query.HasFilter() && !query.AllowScan {
		return nil, fmt.Errorf("listing beads: %w", ErrQueryRequiresScan)
	}
	var result []Bead
	for _, b := range m.beads {
		if !query.Matches(b) {
			continue
		}
		result = append(result, cloneBead(b))
	}
	sortBeadsForQuery(result, query.Sort)
	if query.Limit > 0 && len(result) > query.Limit {
		result = result[:query.Limit]
	}
	return result, nil
}

// ListOpen returns non-closed beads in creation order by default.
func (o *memQueryOps) ListOpen(status ...string) ([]Bead, error) {
	m := o.owner
	query := ListQuery{AllowScan: true}
	if len(status) > 0 {
		query.Status = status[0]
	}
	return m.List(query)
}

// Ready returns all open beads with no open blocking dependencies, in
// creation order.
func (o *memQueryOps) Ready() ([]Bead, error) {
	m := o.owner
	m.mu.Lock()
	defer m.mu.Unlock()

	statusByID := make(map[string]string, len(m.beads))
	for _, bead := range m.beads {
		statusByID[bead.ID] = bead.Status
	}

	var result []Bead
	for _, b := range m.beads {
		if b.Status != "open" {
			continue
		}
		if IsReadyExcludedType(b.Type) {
			continue
		}
		if !hasOpenBlockingDependency(b.ID, m.deps, statusByID) {
			result = append(result, cloneBead(b))
		}
	}
	return result, nil
}

func hasOpenBlockingDependency(id string, deps []Dep, statusByID map[string]string) bool {
	for _, dep := range deps {
		if dep.IssueID != id || !isBlockingDependencyType(dep.Type) {
			continue
		}
		if statusByID[dep.DependsOnID] != "closed" {
			return true
		}
	}
	return false
}

func isBlockingDependencyType(depType string) bool {
	switch depType {
	case "blocks", "waits-for", "conditional-blocks":
		return true
	default:
		return false
	}
}

// Get retrieves a bead by ID. Returns a wrapped ErrNotFound if the ID does
// not exist.
func (o *memQueryOps) Get(id string) (Bead, error) {
	m := o.owner
	m.mu.Lock()
	defer m.mu.Unlock()

	for _, b := range m.beads {
		if b.ID == id {
			return cloneBead(b), nil
		}
	}
	return Bead{}, fmt.Errorf("getting bead %q: %w", id, ErrNotFound)
}

// Children returns all non-closed beads whose ParentID matches the given ID,
// in creation order by default.
func (o *memQueryOps) Children(parentID string, opts ...QueryOpt) ([]Bead, error) {
	m := o.owner
	return m.List(ListQuery{
		ParentID:      parentID,
		IncludeClosed: HasOpt(opts, IncludeClosed),
		Sort:          SortCreatedAsc,
	})
}

// ListByLabel returns non-closed beads matching an exact label string by
// default. Results are returned in reverse creation order (newest first).
// Limit controls max results (0 = unlimited).
func (o *memQueryOps) ListByLabel(label string, limit int, opts ...QueryOpt) ([]Bead, error) {
	m := o.owner
	return m.List(ListQuery{
		Label:         label,
		Limit:         limit,
		IncludeClosed: HasOpt(opts, IncludeClosed),
		Sort:          SortCreatedDesc,
	})
}

// ListByAssignee returns beads assigned to the given agent with the specified
// status. Limit controls max results (0 = unlimited).
func (o *memQueryOps) ListByAssignee(assignee, status string, limit int) ([]Bead, error) {
	m := o.owner
	return m.List(ListQuery{
		Assignee: assignee,
		Status:   status,
		Limit:    limit,
		Sort:     SortCreatedDesc,
	})
}

// ListByMetadata returns non-closed beads whose metadata contains all
// key-value pairs in filters by default. Limit controls max results
// (0 = unlimited).
func (o *memQueryOps) ListByMetadata(filters map[string]string, limit int, opts ...QueryOpt) ([]Bead, error) {
	m := o.owner
	return m.List(ListQuery{
		Metadata:      filters,
		Limit:         limit,
		IncludeClosed: HasOpt(opts, IncludeClosed),
		Sort:          SortCreatedDesc,
	})
}

// SetMetadata sets a key-value metadata pair on a bead. Returns a wrapped
// ErrNotFound if the bead does not exist.
func (o *memMutationOps) SetMetadata(id, key, value string) error {
	m := o.owner
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, b := range m.beads {
		if b.ID == id {
			if b.Metadata == nil {
				m.beads[i].Metadata = make(map[string]string)
			}
			m.beads[i].Metadata[key] = value
			return nil
		}
	}
	return fmt.Errorf("setting metadata on %q: %w", id, ErrNotFound)
}

// SetMetadataBatch atomically sets multiple key-value metadata pairs on a bead.
func (o *memMutationOps) SetMetadataBatch(id string, kvs map[string]string) error {
	m := o.owner
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, b := range m.beads {
		if b.ID == id {
			if b.Metadata == nil {
				m.beads[i].Metadata = make(map[string]string)
			}
			for k, v := range kvs {
				m.beads[i].Metadata[k] = v
			}
			return nil
		}
	}
	return fmt.Errorf("setting metadata batch on %q: %w", id, ErrNotFound)
}

// Delete removes a bead from the in-memory store.
func (o *memMutationOps) Delete(id string) error {
	m := o.owner
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, b := range m.beads {
		if b.ID == id {
			m.beads = append(m.beads[:i], m.beads[i+1:]...)
			return nil
		}
	}
	return fmt.Errorf("deleting bead %q: %w", id, ErrNotFound)
}

// Ping always succeeds for MemStore (in-memory, always available).
func (o *memQueryOps) Ping() error {
	return nil
}

// DepAdd records a dependency: issueID depends on dependsOnID.
func (o *memDependencyOps) DepAdd(issueID, dependsOnID, depType string) error {
	m := o.owner
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, d := range m.deps {
		if d.IssueID == issueID && d.DependsOnID == dependsOnID && d.Type == depType {
			return nil
		}
		if d.IssueID == issueID && d.DependsOnID == dependsOnID && d.Type != "parent-child" && depType != "parent-child" {
			m.deps[i].Type = depType
			return nil
		}
	}
	m.deps = append(m.deps, Dep{
		IssueID:     issueID,
		DependsOnID: dependsOnID,
		Type:        depType,
	})
	return nil
}

// DepRemove removes a dependency between two beads.
func (o *memDependencyOps) DepRemove(issueID, dependsOnID string) error {
	m := o.owner
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, d := range m.deps {
		if d.IssueID == issueID && d.DependsOnID == dependsOnID {
			m.deps = append(m.deps[:i], m.deps[i+1:]...)
			return nil
		}
	}
	return nil // removing nonexistent dep is a no-op
}

// DepList returns dependencies for a bead. Direction "down" (default)
// returns what this bead depends on; "up" returns what depends on this bead.
func (o *memDependencyOps) DepList(id, direction string) ([]Dep, error) {
	m := o.owner
	m.mu.Lock()
	defer m.mu.Unlock()
	var result []Dep
	for _, d := range m.deps {
		switch direction {
		case "up":
			if d.DependsOnID == id {
				result = append(result, d)
			}
		default: // "down" or empty
			if d.IssueID == id {
				result = append(result, d)
			}
		}
	}
	return result, nil
}
