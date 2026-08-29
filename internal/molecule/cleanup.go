package molecule

import (
	"cmp"
	"slices"
	"strings"

	"github.com/gastownhall/gascity/internal/beads"
)

// ListSubtree returns the root bead and all transitive parent-child
// descendants, including already-closed beads so nested open descendants are
// still reachable through a closed intermediate node.
func ListSubtree(store beads.Store, rootID string) ([]beads.Bead, error) {
	rootID = strings.TrimSpace(rootID)
	if store == nil || rootID == "" {
		return nil, nil
	}
	root, err := store.Get(rootID)
	if err != nil {
		return nil, err
	}

	collector := newSubtreeCollector(root)
	if err := collector.addLogicalMembers(store, root.ID); err != nil {
		return nil, err
	}
	if err := collector.addDescendants(store); err != nil {
		return nil, err
	}
	return collector.beads, nil
}

type subtreeCollector struct {
	seen  map[string]struct{}
	beads []beads.Bead
	queue []string
}

func newSubtreeCollector(root beads.Bead) subtreeCollector {
	return subtreeCollector{
		seen:  map[string]struct{}{root.ID: {}},
		beads: []beads.Bead{root},
		queue: []string{root.ID},
	}
}

func (collector *subtreeCollector) addLogicalMembers(store beads.Store, rootID string) error {
	members, err := store.ListByMetadata(map[string]string{"gc.root_bead_id": rootID}, 0, beads.IncludeClosed)
	if err != nil {
		return err
	}
	for _, member := range members {
		collector.add(member)
	}
	return nil
}

func (collector *subtreeCollector) addDescendants(store beads.Store) error {
	queueCount := len(collector.queue)
	for queueCount > 0 {
		parentID := collector.queue[0]
		collector.queue = collector.queue[1:]
		queueCount--
		children, err := store.Children(parentID, beads.IncludeClosed)
		if err != nil {
			return err
		}
		queueCount += collector.addAll(children)
	}
	return nil
}

func (collector *subtreeCollector) addAll(beadsToAdd []beads.Bead) int {
	added := 0
	for _, bead := range beadsToAdd {
		if collector.add(bead) {
			added++
		}
	}
	return added
}

func (collector *subtreeCollector) add(bead beads.Bead) bool {
	if bead.ID == "" {
		return false
	}
	if _, exists := collector.seen[bead.ID]; exists {
		return false
	}
	collector.seen[bead.ID] = struct{}{}
	collector.beads = append(collector.beads, bead)
	collector.queue = append(collector.queue, bead.ID)
	return true
}

// CloseSubtree closes the root bead and every open descendant. Descendants are
// closed before the root so stores with stricter parent/child close rules can
// still accept the operation.
func CloseSubtree(store beads.Store, rootID string) (int, error) {
	matched, err := ListSubtree(store, rootID)
	if err != nil {
		return 0, err
	}
	orderSubtreeForClose(matched)
	ids := openSubtreeIDs(matched)
	if len(ids) == 0 {
		return 0, nil
	}
	return store.CloseAll(ids, nil)
}

func orderSubtreeForClose(matched []beads.Bead) {
	byID := make(map[string]beads.Bead, len(matched))
	for _, bead := range matched {
		byID[bead.ID] = bead
	}
	depthMemo := make(map[string]int, len(matched))
	depth := func(id string) int { return subtreeDepth(id, byID, depthMemo) }
	slices.SortFunc(matched, func(a, b beads.Bead) int {
		if da, db := depth(a.ID), depth(b.ID); da != db {
			return cmp.Compare(db, da)
		}
		return cmp.Compare(a.ID, b.ID)
	})
}

func subtreeDepth(id string, byID map[string]beads.Bead, depthMemo map[string]int) int {
	const visitingDepth = -1
	if d, ok := depthMemo[id]; ok {
		if d == visitingDepth {
			return 0
		}
		return d
	}
	bead, ok := byID[id]
	if !ok {
		return 0
	}
	parentID := strings.TrimSpace(bead.ParentID)
	if parentID == "" || parentID == id {
		depthMemo[id] = 0
		return 0
	}
	parent, ok := byID[parentID]
	if !ok || parent.ID == "" {
		depthMemo[id] = 0
		return 0
	}
	depthMemo[id] = visitingDepth
	d := subtreeDepth(parentID, byID, depthMemo) + 1
	depthMemo[id] = d
	return d
}

func openSubtreeIDs(matched []beads.Bead) []string {
	ids := make([]string, 0, len(matched))
	for _, bead := range matched {
		if bead.ID == "" || bead.Status == "closed" {
			continue
		}
		ids = append(ids, bead.ID)
	}
	return ids
}
