package main

import (
	"errors"
	"fmt"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
)

// wispGC performs mechanical garbage collection of closed molecules that
// have exceeded their TTL. Follows the nil-guard tracker pattern used by
// crashTracker and idleTracker: nil means disabled.
type wispGC interface {
	// shouldRun returns true if enough time has elapsed since the last run.
	shouldRun(_ time.Time) bool

	// runGC lists closed molecules, deletes those older than TTL, and returns
	// the count of purged entries. Errors from individual deletes are
	// best-effort and surfaced without stopping the purge; the returned error
	// also covers list failures.
	runGC(_ beads.Store, _ time.Time) (int, error)
}

// memoryWispGC is the production implementation of wispGC.
type memoryWispGC struct {
	interval time.Duration
	ttl      time.Duration
	lastRun  time.Time
}

var (
	_ = (*memoryWispGC).shouldRun
	_ = (*memoryWispGC).runGC
)

// newWispGC creates a wisp GC tracker. Returns nil if disabled (interval or
// TTL is zero). Callers nil-guard before use.
func newWispGC(interval, ttl time.Duration) wispGC {
	if interval <= 0 || ttl <= 0 {
		return nil
	}
	return &memoryWispGC{
		interval: interval,
		ttl:      ttl,
	}
}

func (m *memoryWispGC) shouldRun(now time.Time) bool {
	return now.Sub(m.lastRun) >= m.interval
}

func (m *memoryWispGC) runGC(store beads.Store, now time.Time) (int, error) {
	m.lastRun = now
	if store == nil {
		return 0, fmt.Errorf("listing closed molecules: bead store unavailable")
	}

	entries, err := store.List(beads.ListQuery{Status: "closed", Type: "molecule"})
	if err != nil {
		return 0, fmt.Errorf("listing closed molecules: %w", err)
	}

	cutoff := now.Add(-m.ttl)
	purged, deleteErr := purgeExpiredBeadClosures(store, entries, cutoff)

	trackEntries, trackErr := store.List(beads.ListQuery{Status: "closed", Label: labelOrderTracking})
	if trackErr == nil {
		trackPurged, trackDeleteErr := purgeExpiredBeadRoots(store, trackEntries, cutoff)
		purged += trackPurged
		deleteErr = errors.Join(deleteErr, trackDeleteErr)
	} else {
		deleteErr = errors.Join(deleteErr, fmt.Errorf("listing closed order-tracking beads: %w", trackErr))
	}

	return purged, deleteErr
}

func purgeExpiredBeadClosures(store beads.Store, entries []beads.Bead, cutoff time.Time) (int, error) {
	return purgeExpiredBeads(store, entries, cutoff, deleteExpiredBeadClosure)
}

func purgeExpiredBeadRoots(store beads.Store, entries []beads.Bead, cutoff time.Time) (int, error) {
	return purgeExpiredBeads(store, entries, cutoff, deleteWorkflowBead)
}

func purgeExpiredBeads(store beads.Store, entries []beads.Bead, cutoff time.Time, deleteFn func(beads.Store, string) error) (int, error) {
	purged := 0
	var deleteErr error
	for _, entry := range entries {
		if entry.CreatedAt.IsZero() || !entry.CreatedAt.Before(cutoff) {
			continue
		}
		if err := deleteFn(store, entry.ID); err != nil {
			deleteErr = errors.Join(deleteErr, fmt.Errorf("deleting expired bead %q: %w", entry.ID, err))
			continue
		}
		purged++
	}
	return purged, deleteErr
}

func deleteExpiredBeadClosure(store beads.Store, rootID string) error {
	// deleteWorkflowBead removes every dependency attached to each closure
	// member before deleting the bead. Only use the closure deleter for roots
	// whose full ownership tree is safe to collect.
	ids, err := collectExpiredBeadClosure(store, rootID)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := deleteWorkflowBead(store, id); err != nil {
			return err
		}
	}
	return nil
}

func collectExpiredBeadClosure(store beads.Store, rootID string) ([]string, error) {
	if store == nil {
		return nil, fmt.Errorf("bead store unavailable")
	}
	rootOwned, err := listExpiredBeadRootOwned(store, rootID)
	if err != nil {
		return nil, err
	}
	walker := expiredBeadClosureWalker{
		store:     store,
		rootID:    rootID,
		rootOwned: rootOwned,
		seen:      make(map[string]struct{}, len(rootOwned)+1),
		ids:       make([]string, 0, len(rootOwned)+1),
	}
	if err := walker.visit(rootID); err != nil {
		return nil, err
	}
	return walker.ids, nil
}

func listExpiredBeadRootOwned(store beads.Store, rootID string) ([]string, error) {
	rootOwned := make([]string, 0, 4)
	related, err := store.List(beads.ListQuery{
		Metadata:      map[string]string{"gc.root_bead_id": rootID},
		IncludeClosed: true,
	})
	if err != nil {
		return nil, fmt.Errorf("list workflow-owned beads for %s: %w", rootID, err)
	}
	for _, bead := range related {
		if bead.ID != "" && bead.ID != rootID {
			rootOwned = append(rootOwned, bead.ID)
		}
	}
	return rootOwned, nil
}

type expiredBeadClosureWalker struct {
	store     beads.Store
	rootID    string
	rootOwned []string
	seen      map[string]struct{}
	ids       []string
}

func (w *expiredBeadClosureWalker) visit(id string) error {
	if id == "" {
		return nil
	}
	if _, ok := w.seen[id]; ok {
		return nil
	}
	w.seen[id] = struct{}{}

	if id == w.rootID {
		if err := w.visitRootOwned(); err != nil {
			return err
		}
	}

	// Treat structural parentage as workflow ownership. Some molecule step
	// beads are linked only by ParentID / parent-child deps and do not carry
	// gc.root_bead_id metadata, so GC must follow those ownership edges while
	// still ignoring non-ownership deps such as blocks or waits-for.
	if err := w.visitChildren(id); err != nil {
		return err
	}
	if err := w.visitParentChildDependents(id); err != nil {
		return err
	}

	w.ids = append(w.ids, id)
	return nil
}

func (w *expiredBeadClosureWalker) visitRootOwned() error {
	for _, relatedID := range w.rootOwned {
		if err := w.visit(relatedID); err != nil {
			return err
		}
	}
	return nil
}

func (w *expiredBeadClosureWalker) visitChildren(id string) error {
	children, err := w.store.Children(id, beads.IncludeClosed)
	if err != nil {
		return fmt.Errorf("list children for %s: %w", id, err)
	}
	for _, child := range children {
		if err := w.visit(child.ID); err != nil {
			return err
		}
	}
	return nil
}

func (w *expiredBeadClosureWalker) visitParentChildDependents(id string) error {
	upDeps, err := w.store.DepList(id, "up")
	if err != nil {
		return fmt.Errorf("list dependents for %s: %w", id, err)
	}
	for _, dep := range upDeps {
		if dep.Type != "parent-child" || dep.IssueID == "" {
			continue
		}
		if err := w.visit(dep.IssueID); err != nil {
			return err
		}
	}
	return nil
}
