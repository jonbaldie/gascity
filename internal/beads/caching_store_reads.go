package beads

import (
	"errors"
	"fmt"
	"time"
)

// List returns beads matching the query. Active-bead queries are served from
// cache when available. IncludeClosed queries merge cached active results with
// backing-store history when possible so callers keep the old best-effort
// behavior from ListByLabel/ListByMetadata during transient bd failures.
func (c *CachingStore) List(query ListQuery) ([]Bead, error) {
	if err := validateListQuery(query); err != nil {
		return nil, err
	}
	if query.Live || query.ParentID != "" {
		return c.listFromBacking(query)
	}
	return c.listFromCache(query)
}

func validateListQuery(query ListQuery) error {
	if !query.HasFilter() && !query.AllowScan {
		return fmt.Errorf("listing beads: %w", ErrQueryRequiresScan)
	}
	return nil
}

func (c *CachingStore) listFromBacking(query ListQuery) ([]Bead, error) {
	c.mu.RLock()
	startSeq := c.mutationSeq
	c.mu.RUnlock()
	items, err := c.backing.List(query)
	if err == nil {
		items = c.refreshCachedBeads(query, startSeq, items)
	}
	return items, err
}

func (c *CachingStore) listFromCache(query ListQuery) ([]Bead, error) {
	c.mu.RLock()
	if !isActiveCacheState(c.state) {
		c.mu.RUnlock()
		return c.backing.List(query)
	}
	if len(c.dirty) > 0 {
		c.mu.RUnlock()
		return c.backing.List(query)
	}
	// PrimeActive loads the full active set (open + in_progress), so
	// active-only queries are complete even before the history prime finishes.
	cached := cachedListItemsLocked(c, query)
	c.mu.RUnlock()
	return c.completeCachedList(query, cached)
}

func isActiveCacheState(state cacheState) bool {
	return state == cacheLive || state == cachePartial
}

func cachedListItemsLocked(c *CachingStore, query ListQuery) []Bead {
	cached := make([]Bead, 0, len(c.beads))
	for _, b := range c.beads {
		if query.Matches(b) {
			cached = append(cached, cloneBead(b))
		}
	}
	return cached
}

func (c *CachingStore) completeCachedList(query ListQuery, cached []Bead) ([]Bead, error) {
	if !query.IncludesClosed() {
		return finishCachedList(cached, query.Sort, query.Limit)
	}
	// The cache never has a complete closed-only or parent-history view, so
	// preserve the old backing-store behavior for those query shapes.
	if query.Status == "closed" || query.ParentID != "" {
		return c.backing.List(query)
	}
	all, err := c.backing.List(query)
	if err != nil {
		return finishCachedList(cached, query.Sort, query.Limit)
	}
	return finishCachedList(mergeCachedList(cached, all), query.Sort, query.Limit)
}

func finishCachedList(items []Bead, sort SortOrder, limit int) ([]Bead, error) {
	sortBeadsForQuery(items, sort)
	if limit > 0 && len(items) > limit {
		items = items[:limit]
	}
	return items, nil
}

func mergeCachedList(cached, all []Bead) []Bead {
	seen := make(map[string]bool, len(cached))
	for _, b := range cached {
		seen[b.ID] = true
	}
	for _, b := range all {
		if seen[b.ID] {
			continue
		}
		cached = append(cached, b)
		seen[b.ID] = true
	}
	return cached
}

// CachedList returns query results from the in-memory cache only. The boolean
// reports whether the cache was initialized enough to answer without touching
// the backing store. Dirty entries are returned from the last observed
// snapshot; callers must treat this as a read model that may lag writes or
// reconciliation by one tick.
func (c *CachingStore) CachedList(query ListQuery) ([]Bead, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.state != cacheLive && c.state != cachePartial {
		return nil, false
	}
	cached := make([]Bead, 0, len(c.beads))
	for _, b := range c.beads {
		if !query.Matches(b) {
			continue
		}
		cached = append(cached, cloneBead(b))
	}
	sortBeadsForQuery(cached, query.Sort)
	if query.Limit > 0 && len(cached) > query.Limit {
		cached = cached[:query.Limit]
	}
	return cached, true
}

func (c *CachingStore) refreshCachedBeads(query ListQuery, startSeq uint64, items []Bead) []Bead {
	refreshedParents, removedParents := c.refreshStaleParents(query.ParentID, items)
	if len(items) == 0 && len(refreshedParents) == 0 && len(removedParents) == 0 {
		return items
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !isActiveCacheState(c.state) {
		return items
	}
	refreshed := c.applyRefreshedItemsLocked(query, startSeq, items)
	c.applyRefreshedParentsLocked(startSeq, refreshedParents)
	c.removeRefreshedParentsLocked(startSeq, removedParents)
	c.markFreshLocked(time.Now())
	c.updateStatsLocked()
	return refreshed
}

func (c *CachingStore) refreshStaleParents(parentID string, items []Bead) (map[string]Bead, map[string]struct{}) {
	refreshedParents := make(map[string]Bead)
	removedParents := make(map[string]struct{})
	for _, id := range c.staleParentCacheIDs(parentID, items) {
		fresh, err := c.backing.Get(id)
		switch {
		case err == nil:
			refreshedParents[id] = cloneBead(fresh)
		case errors.Is(err, ErrNotFound):
			removedParents[id] = struct{}{}
		default:
			c.recordProblem("refresh parent cache during list", fmt.Errorf("%s: %w", id, err))
		}
	}
	return refreshedParents, removedParents
}

func (c *CachingStore) applyRefreshedItemsLocked(query ListQuery, startSeq uint64, items []Bead) []Bead {
	refreshed := make([]Bead, 0, len(items))
	for _, item := range items {
		current, ok := c.applyRefreshedItemLocked(query, startSeq, item)
		if ok {
			refreshed = append(refreshed, current)
		}
	}
	return refreshed
}

func (c *CachingStore) applyRefreshedItemLocked(query ListQuery, startSeq uint64, item Bead) (Bead, bool) {
	if c.deletedSeq[item.ID] > startSeq {
		return Bead{}, false
	}
	if c.beadSeq[item.ID] > startSeq {
		current, ok := c.beads[item.ID]
		if !ok || !query.Matches(current) {
			return Bead{}, false
		}
		return cloneBead(current), true
	}
	c.beads[item.ID] = cloneBead(item)
	c.clearRefreshStateLocked(item.ID)
	if !query.Matches(item) {
		return Bead{}, false
	}
	return cloneBead(item), true
}

func (c *CachingStore) applyRefreshedParentsLocked(startSeq uint64, parents map[string]Bead) {
	for id, bead := range parents {
		if !c.canApplyRefreshLocked(id, startSeq) {
			continue
		}
		c.beads[id] = bead
		c.clearRefreshStateLocked(id)
	}
}

func (c *CachingStore) removeRefreshedParentsLocked(startSeq uint64, parents map[string]struct{}) {
	for id := range parents {
		if !c.canApplyRefreshLocked(id, startSeq) {
			continue
		}
		delete(c.beads, id)
		delete(c.deps, id)
		c.clearRefreshStateLocked(id)
	}
}

func (c *CachingStore) canApplyRefreshLocked(id string, startSeq uint64) bool {
	return c.deletedSeq[id] <= startSeq && c.beadSeq[id] <= startSeq
}

func (c *CachingStore) clearRefreshStateLocked(id string) {
	delete(c.dirty, id)
	delete(c.deletedSeq, id)
	delete(c.beadSeq, id)
}

func (c *CachingStore) staleParentCacheIDs(parentID string, fresh []Bead) []string {
	if parentID == "" {
		return nil
	}

	freshIDs := make(map[string]struct{}, len(fresh))
	for _, item := range fresh {
		freshIDs[item.ID] = struct{}{}
	}

	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.state != cacheLive && c.state != cachePartial {
		return nil
	}

	var stale []string
	for id, bead := range c.beads {
		if bead.ParentID != parentID {
			continue
		}
		if _, ok := freshIDs[id]; ok {
			continue
		}
		stale = append(stale, id)
	}
	return stale
}

// ListOpen returns all cached beads, optionally filtered by status.
func (c *CachingStore) ListOpen(status ...string) ([]Bead, error) {
	query := ListQuery{AllowScan: true}
	if len(status) > 0 {
		query.Status = status[0]
	}
	return c.List(query)
}

// Get returns a single bead by ID from the cache or backing store.
func (c *CachingStore) Get(id string) (Bead, error) {
	c.mu.RLock()
	active := c.state == cacheLive || c.state == cachePartial
	_, dirty := c.dirty[id]
	startSeq := c.mutationSeq
	if active && !dirty {
		if b, ok := c.beads[id]; ok {
			c.mu.RUnlock()
			return cloneBead(b), nil
		}
	}
	c.mu.RUnlock()
	if active && dirty {
		return c.refreshDirtyGet(id, startSeq)
	}
	return c.backing.Get(id)
}

func (c *CachingStore) refreshDirtyGet(id string, startSeq uint64) (Bead, error) {
	fresh, err := c.backing.Get(id)
	if err != nil {
		return Bead{}, err
	}

	c.mu.Lock()
	if c.state != cacheLive && c.state != cachePartial {
		c.mu.Unlock()
		return fresh, nil
	}
	if c.deletedSeq[id] > startSeq {
		c.mu.Unlock()
		return Bead{}, ErrNotFound
	}
	if c.beadSeq[id] > startSeq {
		current, useBacking, currentErr := c.currentDirtyGetLocked(id)
		c.mu.Unlock()
		if useBacking {
			return c.backing.Get(id)
		}
		return current, currentErr
	}
	c.beads[id] = cloneBead(fresh)
	delete(c.dirty, id)
	delete(c.deletedSeq, id)
	delete(c.beadSeq, id)
	c.markFreshLocked(time.Now())
	c.updateStatsLocked()
	c.mu.Unlock()
	return fresh, nil
}

func (c *CachingStore) currentDirtyGetLocked(id string) (Bead, bool, error) {
	if _, stillDirty := c.dirty[id]; stillDirty {
		return Bead{}, true, nil
	}
	if current, ok := c.beads[id]; ok {
		return cloneBead(current), false, nil
	}
	return Bead{}, false, ErrNotFound
}

// Ready returns open beads whose blocking deps are all closed.
func (c *CachingStore) Ready() ([]Bead, error) {
	c.mu.RLock()
	statusByID, depsByID, openBeads, cacheReady := c.readySnapshotLocked()
	c.mu.RUnlock()
	if cacheReady {
		return readyCachedBeads(statusByID, depsByID, openBeads), nil
	}
	return c.backing.Ready()
}

func (c *CachingStore) readySnapshotLocked() (map[string]string, map[string][]Dep, []Bead, bool) {
	if c.state != cacheLive || len(c.dirty) > 0 {
		return nil, nil, nil, false
	}
	statusByID := make(map[string]string, len(c.beads))
	depsByID := make(map[string][]Dep, len(c.deps))
	openBeads := make([]Bead, 0, len(c.beads))
	for _, b := range c.beads {
		statusByID[b.ID] = b.Status
		if b.Status == "open" && !IsReadyExcludedType(b.Type) {
			openBeads = append(openBeads, cloneBead(b))
		}
	}
	for _, b := range openBeads {
		depsByID[b.ID] = cloneDeps(c.deps[b.ID])
	}
	return statusByID, depsByID, openBeads, true
}

func readyCachedBeads(statusByID map[string]string, depsByID map[string][]Dep, openBeads []Bead) []Bead {
	result := make([]Bead, 0, len(openBeads))
	for _, b := range openBeads {
		if hasKnownOpenBlockingDependency(depsByID[b.ID], statusByID) {
			continue
		}
		result = append(result, cloneBead(b))
	}
	return result
}

func hasKnownOpenBlockingDependency(deps []Dep, statusByID map[string]string) bool {
	for _, dep := range deps {
		if !isBlockingDependencyType(dep.Type) {
			continue
		}
		if status, known := statusByID[dep.DependsOnID]; known && status != "closed" {
			return true
		}
	}
	return false
}

// Children returns beads with the given parent ID.
func (c *CachingStore) Children(parentID string, opts ...QueryOpt) ([]Bead, error) {
	return c.List(ListQuery{
		ParentID:      parentID,
		IncludeClosed: HasOpt(opts, IncludeClosed),
		Sort:          SortCreatedAsc,
	})
}

// ListByLabel returns beads matching the given label. By default, serves from
// cache only (non-closed beads). Pass IncludeClosed to also query the backing
// store for closed beads and merge results.
func (c *CachingStore) ListByLabel(label string, limit int, opts ...QueryOpt) ([]Bead, error) {
	return c.List(ListQuery{
		Label:         label,
		Limit:         limit,
		IncludeClosed: HasOpt(opts, IncludeClosed),
		Sort:          SortCreatedDesc,
	})
}

// ListByAssignee returns beads assigned to the given agent with matching status.
func (c *CachingStore) ListByAssignee(assignee, status string, limit int) ([]Bead, error) {
	return c.List(ListQuery{
		Assignee: assignee,
		Status:   status,
		Limit:    limit,
		Sort:     SortCreatedDesc,
	})
}

// ListByMetadata filters beads by metadata key-value pairs. By default, serves
// from cache only (non-closed beads). Pass IncludeClosed to also query the
// backing store for closed beads and merge results.
func (c *CachingStore) ListByMetadata(filters map[string]string, limit int, opts ...QueryOpt) ([]Bead, error) {
	return c.List(ListQuery{
		Metadata:      filters,
		Limit:         limit,
		IncludeClosed: HasOpt(opts, IncludeClosed),
		Sort:          SortCreatedDesc,
	})
}

func matchesMetadata(b Bead, filters map[string]string) bool {
	for k, v := range filters {
		if b.Metadata[k] != v {
			return false
		}
	}
	return true
}

// DepList returns dependencies for a bead in the given direction.
func (c *CachingStore) DepList(id, direction string) ([]Dep, error) {
	c.mu.RLock()
	if c.state == cacheLive {
		if direction == "down" || direction == "" {
			if deps, ok := c.deps[id]; ok {
				c.mu.RUnlock()
				return cloneDeps(deps), nil
			}
			// Dep not cached yet - fetch from backing and cache it.
			c.mu.RUnlock()
			deps, err := c.backing.DepList(id, direction)
			if err != nil {
				return nil, err
			}
			c.mu.Lock()
			c.deps[id] = cloneDeps(deps)
			c.mu.Unlock()
			return deps, nil
		}
		// Reverse lookups are only partially cached; defer to the backing
		// store so callers do not observe incomplete results.
		c.mu.RUnlock()
		return c.backing.DepList(id, direction)
	}
	c.mu.RUnlock()
	return c.backing.DepList(id, direction)
}

// Ping delegates to the backing store.
func (c *CachingStore) Ping() error {
	return c.backing.Ping()
}
