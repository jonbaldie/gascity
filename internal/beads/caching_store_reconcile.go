package beads

import (
	"context"
	"time"
)

func (c *CachingStore) reconcileLoop(ctx context.Context) {
	timer := time.NewTimer(cacheReconcilePollInterval)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}

		if c.nextReconcileDelay(time.Now()) == 0 && c.reconciling.CompareAndSwap(false, true) {
			c.runReconciliation()
			c.reconciling.Store(false)
		}

		next := c.nextReconcileDelay(time.Now())
		if next <= 0 || next > cacheReconcilePollInterval {
			next = cacheReconcilePollInterval
		}
		timer.Reset(next)
	}
}

func (c *CachingStore) adaptiveIntervalLocked() time.Duration {
	total := len(c.beads)
	switch {
	case total >= 5000:
		return cacheReconcileIntervalLarge
	case total >= 1000:
		return cacheReconcileIntervalMedium
	default:
		return cacheReconcileIntervalSmall
	}
}

func (c *CachingStore) nextReconcileDelay(now time.Time) time.Duration {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if c.state == cacheDegraded || c.lastFreshAt.IsZero() {
		return 0
	}

	lastFullScanAt := c.stats.LastReconcileAt
	if lastFullScanAt.IsZero() {
		lastFullScanAt = c.lastFreshAt
	}
	dueAt := lastFullScanAt.Add(c.adaptiveIntervalLocked())
	if !now.Before(dueAt) {
		return 0
	}
	return dueAt.Sub(now)
}

func (c *CachingStore) runReconciliation() {
	start := time.Now()
	startSeq := c.reconcileStartSeq()
	snapshot, ok := c.loadReconcileSnapshot()
	if !ok {
		return
	}
	c.mu.Lock()
	if c.mutationSeq != startSeq {
		notifications := c.applyConcurrentReconcileLocked(snapshot, startSeq, start)
		c.mu.Unlock()
		c.notifyChanges(notifications)
		return
	}

	notifications := c.applyStableReconcileLocked(snapshot, start)
	c.mu.Unlock()
	c.notifyChanges(notifications)
}

type reconcileSnapshot struct {
	beads   map[string]Bead
	deps    map[string][]Dep
	depsErr error
}

func (c *CachingStore) reconcileStartSeq() uint64 {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.mutationSeq
}

func (c *CachingStore) loadReconcileSnapshot() (reconcileSnapshot, bool) {
	fresh, err := c.backing.List(ListQuery{AllowScan: true})
	if err != nil {
		c.recordReconcileFailure(err)
		return reconcileSnapshot{}, false
	}
	freshByID := make(map[string]Bead, len(fresh))
	for _, bead := range fresh {
		freshByID[bead.ID] = cloneBead(bead)
	}
	depMap, depErr := c.fetchDepsForIDs(beadIDs(freshByID))
	if depErr != nil {
		c.recordProblem("refresh dep cache during reconcile", depErr)
	}
	return reconcileSnapshot{beads: freshByID, deps: depMap, depsErr: depErr}, true
}

func (c *CachingStore) recordReconcileFailure(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.syncFailures++
	if c.syncFailures >= maxCacheSyncFailures && c.state == cacheLive {
		c.state = cacheDegraded
	}
	c.recordProblemLocked("reconcile cache", err)
	c.updateStatsLocked()
}

func (c *CachingStore) applyConcurrentReconcileLocked(snapshot reconcileSnapshot, startSeq uint64, start time.Time) []cacheNotification {
	adds, updates, notifications := c.mergeConcurrentReconcileBeadsLocked(snapshot, startSeq)
	removes, removeNotifications := c.removeConcurrentReconcileBeadsLocked(snapshot.beads, startSeq)
	notifications = append(notifications, removeNotifications...)
	c.finishReconciliationLocked(start, adds, removes, updates)
	return notifications
}

func (c *CachingStore) mergeConcurrentReconcileBeadsLocked(snapshot reconcileSnapshot, startSeq uint64) (int64, int64, []cacheNotification) {
	var adds, updates int64
	notifications := make([]cacheNotification, 0, len(snapshot.beads))
	for id, freshBead := range snapshot.beads {
		if c.deletedSeq[id] > startSeq || c.beadSeq[id] > startSeq {
			continue
		}

		old, exists := c.beads[id]
		switch {
		case !exists:
			adds++
			notifications = append(notifications, cacheNotification{eventType: "bead.created", bead: cloneBead(freshBead)})
		case beadChanged(old, freshBead):
			updates++
			notifications = append(notifications, cacheNotification{eventType: "bead.updated", bead: cloneBead(freshBead)})
		case snapshot.depsErr == nil && depsChanged(c.deps[id], snapshot.deps[id]):
			updates++
			notifications = append(notifications, cacheNotification{eventType: "bead.updated", bead: cloneBead(freshBead)})
		}

		c.beads[id] = cloneBead(freshBead)
		if snapshot.depsErr == nil {
			c.deps[id] = cloneDeps(snapshot.deps[id])
		}
		delete(c.dirty, id)
		delete(c.deletedSeq, id)
		delete(c.beadSeq, id)
	}
	return adds, updates, notifications
}

func (c *CachingStore) removeConcurrentReconcileBeadsLocked(freshBeads map[string]Bead, startSeq uint64) (int64, []cacheNotification) {
	var removes int64
	var notifications []cacheNotification
	for id, old := range c.beads {
		if _, exists := freshBeads[id]; exists {
			continue
		}
		if c.deletedSeq[id] > startSeq || c.beadSeq[id] > startSeq {
			continue
		}
		removes++
		if old.Status != "closed" {
			closed := cloneBead(old)
			closed.Status = "closed"
			notifications = append(notifications, cacheNotification{eventType: "bead.closed", bead: closed})
		}
		delete(c.beads, id)
		delete(c.deps, id)
		delete(c.dirty, id)
		delete(c.deletedSeq, id)
		delete(c.beadSeq, id)
	}
	return removes, notifications
}

func (c *CachingStore) applyStableReconcileLocked(snapshot reconcileSnapshot, start time.Time) []cacheNotification {
	nextDeps, adds, updates, notifications := c.mergeStableReconcileBeadsLocked(snapshot)
	removes, removeNotifications := removeStableReconcileBeads(snapshot.beads, c.beads)
	notifications = append(notifications, removeNotifications...)
	c.beads = snapshot.beads
	c.deps = nextDeps
	c.dirty = make(map[string]struct{})
	c.beadSeq = make(map[string]uint64)
	c.deletedSeq = make(map[string]uint64)
	c.finishReconciliationLocked(start, adds, removes, updates)
	return notifications
}

func (c *CachingStore) mergeStableReconcileBeadsLocked(snapshot reconcileSnapshot) (map[string][]Dep, int64, int64, []cacheNotification) {
	nextDeps := make(map[string][]Dep, len(snapshot.beads))
	var adds, updates int64
	notifications := make([]cacheNotification, 0, len(snapshot.beads))
	for id, freshBead := range snapshot.beads {
		if snapshot.depsErr == nil {
			nextDeps[id] = cloneDeps(snapshot.deps[id])
		} else if deps, ok := c.deps[id]; ok {
			nextDeps[id] = cloneDeps(deps)
		}

		old, exists := c.beads[id]
		switch {
		case !exists:
			adds++
			notifications = append(notifications, cacheNotification{eventType: "bead.created", bead: cloneBead(freshBead)})
		case beadChanged(old, freshBead):
			updates++
			notifications = append(notifications, cacheNotification{eventType: "bead.updated", bead: cloneBead(freshBead)})
		case snapshot.depsErr == nil && depsChanged(c.deps[id], snapshot.deps[id]):
			updates++
			notifications = append(notifications, cacheNotification{eventType: "bead.updated", bead: cloneBead(freshBead)})
		}
	}
	return nextDeps, adds, updates, notifications
}

func removeStableReconcileBeads(freshBeads map[string]Bead, cachedBeads map[string]Bead) (int64, []cacheNotification) {
	var removes int64
	var notifications []cacheNotification
	for id, old := range cachedBeads {
		if _, exists := freshBeads[id]; !exists {
			removes++
			if old.Status == "closed" {
				continue
			}
			closed := cloneBead(old)
			closed.Status = "closed"
			notifications = append(notifications, cacheNotification{eventType: "bead.closed", bead: closed})
		}
	}
	return removes, notifications
}

func (c *CachingStore) finishReconciliationLocked(start time.Time, adds, removes, updates int64) {
	c.syncFailures = 0
	if c.state == cacheDegraded {
		c.state = cacheLive
	}
	now := time.Now()
	c.stats.LastReconcileAt = now
	c.stats.LastReconcileMs = float64(time.Since(start).Microseconds()) / 1000.0
	c.stats.Adds += adds
	c.stats.Removes += removes
	c.stats.Updates += updates
	c.markFreshLocked(now)
	c.updateStatsLocked()
}
