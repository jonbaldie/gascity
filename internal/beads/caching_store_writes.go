package beads

import (
	"errors"
	"fmt"
	"time"
)

type refreshedBead struct {
	id   string
	bead Bead
}

// Create passes through to the backing store and updates the cache.
func (c *CachingStore) Create(b Bead) (Bead, error) {
	created, err := c.backing.Create(b)
	if err != nil {
		return created, err
	}

	if fresh, err := c.backing.Get(created.ID); err == nil {
		created = fresh
	} else if !errors.Is(err, ErrNotFound) {
		c.recordProblem("refresh bead after create", fmt.Errorf("%s: %w", created.ID, err))
	}

	c.mu.Lock()
	c.noteMutationLocked(created.ID)
	c.beads[created.ID] = cloneBead(created)
	delete(c.dirty, created.ID)
	delete(c.deletedSeq, created.ID)
	c.markFreshLocked(time.Now())
	c.updateStatsLocked()
	c.mu.Unlock()

	c.notifyChange("bead.created", created)
	return created, nil
}

// Update passes through to the backing store and refreshes the cache.
func (c *CachingStore) Update(id string, opts UpdateOpts) error {
	if err := c.backing.Update(id, opts); err != nil {
		return err
	}

	// Re-fetch from backing to get the authoritative state.
	fresh, err := c.backing.Get(id)
	if err != nil {
		c.mu.Lock()
		c.dirty[id] = struct{}{}
		c.mu.Unlock()
		c.recordProblem("refresh bead after update", fmt.Errorf("%s: %w", id, err))
		return nil
	}
	fresh = applyUpdateOptsToBead(fresh, opts)

	c.mu.Lock()
	c.noteMutationLocked(id)
	c.beads[id] = cloneBead(fresh)
	delete(c.dirty, id)
	delete(c.deletedSeq, id)
	c.markFreshLocked(time.Now())
	c.updateStatsLocked()
	c.mu.Unlock()

	c.notifyChange("bead.updated", fresh)
	return nil
}

// Close marks a bead as closed in the backing store and cache.
func (c *CachingStore) Close(id string) error {
	if err := c.backing.Close(id); err != nil {
		return err
	}

	var closed Bead
	var found bool
	if fresh, err := c.backing.Get(id); err == nil {
		closed = fresh
		closed.Status = "closed"
		found = true
	} else if !errors.Is(err, ErrNotFound) {
		c.recordProblem("refresh bead after close", fmt.Errorf("%s: %w", id, err))
	}

	c.mu.Lock()
	c.noteMutationLocked(id)
	if b, ok := c.beads[id]; ok {
		b.Status = "closed"
		c.beads[id] = b
		delete(c.dirty, id)
		delete(c.deletedSeq, id)
		closed = cloneBead(b)
		found = true
		c.markFreshLocked(time.Now())
		c.updateStatsLocked()
	} else if found {
		c.beads[id] = cloneBead(closed)
		delete(c.dirty, id)
		delete(c.deletedSeq, id)
		c.markFreshLocked(time.Now())
		c.updateStatsLocked()
	}
	c.mu.Unlock()

	if found {
		c.notifyChange("bead.closed", closed)
	}
	return nil
}

// CloseAll closes multiple beads and sets metadata on each.
func (c *CachingStore) CloseAll(ids []string, metadata map[string]string) (int, error) {
	n, err := c.backing.CloseAll(ids, metadata)
	if err != nil && n == 0 {
		return n, err
	}

	refreshed, refreshFailed, refreshErr := c.refreshClosedBeads(ids)
	notifications := c.applyClosedBeadRefresh(ids, refreshed, refreshFailed, refreshErr)
	c.notifyChanges(notifications)
	return n, errors.Join(err, refreshErr)
}

func (c *CachingStore) refreshClosedBeads(ids []string) ([]refreshedBead, map[string]struct{}, error) {
	refreshed := make([]refreshedBead, 0, len(ids))
	refreshFailed := make(map[string]struct{})
	var refreshErr error
	for _, id := range ids {
		fresh, err := c.backing.Get(id)
		if err != nil {
			refreshFailed[id] = struct{}{}
			refreshErr = errors.Join(refreshErr, fmt.Errorf("refresh bead after close-all %s: %w", id, err))
			continue
		}
		refreshed = append(refreshed, refreshedBead{id: id, bead: fresh})
	}
	return refreshed, refreshFailed, refreshErr
}

func (c *CachingStore) applyClosedBeadRefresh(ids []string, refreshed []refreshedBead, refreshFailed map[string]struct{}, refreshErr error) []cacheNotification {
	notifications := make([]cacheNotification, 0, len(refreshed))
	c.mu.Lock()
	c.noteMutationLocked(ids...)
	if refreshErr != nil {
		c.recordProblemLocked("close-all refresh", refreshErr)
	}
	for id := range refreshFailed {
		c.dirty[id] = struct{}{}
	}
	for _, item := range refreshed {
		previous, hadPrevious := c.beads[item.id]
		c.beads[item.id] = cloneBead(item.bead)
		delete(c.dirty, item.id)
		delete(c.deletedSeq, item.id)
		if item.bead.Status == "closed" {
			delete(c.deps, item.id)
		}
		if hadPrevious && previous.Status != "closed" && item.bead.Status == "closed" {
			notifications = append(notifications, cacheNotification{
				eventType: "bead.closed",
				bead:      cloneBead(item.bead),
			})
		}
	}
	c.markFreshLocked(time.Now())
	c.updateStatsLocked()
	c.mu.Unlock()
	return notifications
}

// SetMetadata sets a single metadata key-value on a bead.
func (c *CachingStore) SetMetadata(id, key, value string) error {
	if err := c.backing.SetMetadata(id, key, value); err != nil {
		return err
	}

	c.mu.Lock()
	c.noteMutationLocked(id)
	if b, ok := c.beads[id]; ok {
		if b.Metadata == nil {
			b.Metadata = make(map[string]string)
		}
		b.Metadata[key] = value
		c.beads[id] = b
		delete(c.dirty, id)
		delete(c.deletedSeq, id)
	}
	c.markFreshLocked(time.Now())
	c.updateStatsLocked()
	c.mu.Unlock()
	return nil
}

// SetMetadataBatch sets multiple metadata key-values on a bead.
func (c *CachingStore) SetMetadataBatch(id string, kvs map[string]string) error {
	if err := c.backing.SetMetadataBatch(id, kvs); err != nil {
		return err
	}

	c.mu.Lock()
	c.noteMutationLocked(id)
	if b, ok := c.beads[id]; ok {
		if b.Metadata == nil {
			b.Metadata = make(map[string]string, len(kvs))
		}
		for k, v := range kvs {
			b.Metadata[k] = v
		}
		c.beads[id] = b
		delete(c.dirty, id)
		delete(c.deletedSeq, id)
	}
	c.markFreshLocked(time.Now())
	c.updateStatsLocked()
	c.mu.Unlock()
	return nil
}

// DepAdd adds a dependency and updates the cache.
func (c *CachingStore) DepAdd(issueID, dependsOnID, depType string) error {
	if err := c.backing.DepAdd(issueID, dependsOnID, depType); err != nil {
		return err
	}

	c.mu.Lock()
	c.noteMutationLocked(issueID)
	deps := c.deps[issueID]
	for i, d := range deps {
		if d.DependsOnID == dependsOnID {
			deps[i].Type = depType
			c.deps[issueID] = deps
			delete(c.dirty, issueID)
			delete(c.deletedSeq, issueID)
			c.markFreshLocked(time.Now())
			c.updateStatsLocked()
			c.mu.Unlock()
			return nil
		}
	}
	c.deps[issueID] = append(deps, Dep{IssueID: issueID, DependsOnID: dependsOnID, Type: depType})
	delete(c.dirty, issueID)
	delete(c.deletedSeq, issueID)
	c.markFreshLocked(time.Now())
	c.updateStatsLocked()
	c.mu.Unlock()
	return nil
}

// DepRemove removes a dependency and updates the cache.
func (c *CachingStore) DepRemove(issueID, dependsOnID string) error {
	if err := c.backing.DepRemove(issueID, dependsOnID); err != nil {
		return err
	}

	c.mu.Lock()
	c.noteMutationLocked(issueID)
	deps := c.deps[issueID]
	for i, d := range deps {
		if d.DependsOnID == dependsOnID {
			c.deps[issueID] = append(deps[:i], deps[i+1:]...)
			delete(c.dirty, issueID)
			delete(c.deletedSeq, issueID)
			break
		}
	}
	c.markFreshLocked(time.Now())
	c.updateStatsLocked()
	c.mu.Unlock()
	return nil
}

// Delete passes through to the backing store and removes from cache.
func (c *CachingStore) Delete(id string) error {
	if err := c.backing.Delete(id); err != nil {
		return err
	}

	c.mu.Lock()
	seq := c.noteMutationLocked(id)
	delete(c.beads, id)
	delete(c.deps, id)
	delete(c.dirty, id)
	delete(c.beadSeq, id)
	c.deletedSeq[id] = seq
	c.markFreshLocked(time.Now())
	c.updateStatsLocked()
	c.mu.Unlock()
	return nil
}

func applyUpdateOptsToBead(bead Bead, opts UpdateOpts) Bead {
	applyUpdateFields(&bead, opts)
	applyUpdateMetadata(&bead, opts)
	bead.Labels = applyCachingUpdateLabels(bead.Labels, opts)
	return bead
}

func applyCachingUpdateLabels(existing []string, opts UpdateOpts) []string {
	if len(opts.Labels) == 0 && len(opts.RemoveLabels) == 0 {
		return existing
	}
	remove := make(map[string]struct{}, len(opts.RemoveLabels))
	for _, label := range opts.RemoveLabels {
		remove[label] = struct{}{}
	}

	labels := make([]string, 0, len(existing)+len(opts.Labels))
	seen := make(map[string]struct{}, len(existing)+len(opts.Labels))
	for _, label := range append(append([]string(nil), existing...), opts.Labels...) {
		if _, drop := remove[label]; drop {
			continue
		}
		if _, exists := seen[label]; exists {
			continue
		}
		labels = append(labels, label)
		seen[label] = struct{}{}
	}
	return labels
}
