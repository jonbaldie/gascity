package sessionlog

// dagNode is a node in the conversation DAG.
type dagNode struct {
	uuid      string
	parentID  string // parentUuid (empty string = root)
	lineIndex int    // 0-based position in JSONL file
	entry     *Entry
}

// DagResult is the result of resolving a session's DAG to its active
// conversation branch.
type DagResult struct {
	// ActiveBranch is the messages on the active branch, root to tip.
	ActiveBranch []*Entry

	// OrphanedToolUseIDs contains tool_use IDs on the active branch
	// that have no matching tool_result anywhere in the session.
	OrphanedToolUseIDs map[string]bool

	// HasBranches is true if the session has multiple tips (forks).
	HasBranches bool

	// CompactionCount is the number of compact_boundary entries on
	// the active branch.
	CompactionCount int
}

// BuildDag resolves a slice of entries into the active conversation branch.
//
// Algorithm:
//  1. Build maps: uuid → node, parentUuid → children
//  2. Find tips: entries with no children
//  3. Select active tip: most recent timestamp, tiebreaker longest branch
//  4. Walk tip to root via parentUuid chain (following logicalParentUuid
//     across compact boundaries)
//  5. Collect all tool_result IDs from entire session
//  6. Find orphaned tool_use blocks on active branch
func BuildDag(entries []*Entry) *DagResult {
	nodeMap, childrenMap := buildDagMaps(entries)
	tips := dagTips(nodeMap, childrenMap)
	if len(tips) == 0 {
		return &DagResult{}
	}
	best := selectDagTip(tips)
	activeBranch, compactionCount := activeDagBranch(best.node, nodeMap)
	allToolResultIDs := collectAllToolResultIDs(entries)

	return &DagResult{
		ActiveBranch:       activeBranch,
		OrphanedToolUseIDs: findOrphanedToolUses(activeBranch, allToolResultIDs),
		HasBranches:        len(tips) > 1,
		CompactionCount:    compactionCount,
	}
}

func buildDagMaps(entries []*Entry) (map[string]*dagNode, map[string][]string) {
	nodeMap := make(map[string]*dagNode)
	childrenMap := make(map[string][]string) // parentUuid → child uuids
	for i, e := range entries {
		if e.UUID == "" {
			continue
		}
		node := &dagNode{
			uuid:      e.UUID,
			parentID:  e.ParentUUID,
			lineIndex: i,
			entry:     e,
		}
		nodeMap[e.UUID] = node
		childrenMap[e.ParentUUID] = append(childrenMap[e.ParentUUID], e.UUID)
	}
	return nodeMap, childrenMap
}

type dagTip struct {
	node   *dagNode
	length int
}

func dagTips(nodeMap map[string]*dagNode, childrenMap map[string][]string) []dagTip {
	var tips []dagTip
	for _, node := range nodeMap {
		if len(childrenMap[node.uuid]) == 0 {
			tips = append(tips, dagTip{node: node, length: walkBranchLength(node.uuid, nodeMap)})
		}
	}
	return tips
}

func selectDagTip(tips []dagTip) dagTip {
	best := tips[0]
	for _, t := range tips[1:] {
		bestTs := best.node.entry.Timestamp
		currentTs := t.node.entry.Timestamp
		switch {
		case currentTs.After(bestTs):
			best = t
		case bestTs.After(currentTs):
			// keep best
		default:
			// Same timestamp — prefer longer branch, then later line.
			if t.length > best.length ||
				(t.length == best.length && t.node.lineIndex > best.node.lineIndex) {
				best = t
			}
		}
	}
	return best
}

func activeDagBranch(tip *dagNode, nodeMap map[string]*dagNode) ([]*Entry, int) {
	var activeBranch []*Entry
	visited := make(map[string]bool)
	compactionCount := 0

	current := tip
	for current != nil && !visited[current.uuid] {
		visited[current.uuid] = true
		activeBranch = append(activeBranch, current.entry)
		if current.entry.IsCompactBoundary() {
			compactionCount++
		}

		current = activeDagParent(current, nodeMap, visited)
	}

	for i, j := 0, len(activeBranch)-1; i < j; i, j = i+1, j-1 {
		activeBranch[i], activeBranch[j] = activeBranch[j], activeBranch[i]
	}
	return activeBranch, compactionCount
}

func activeDagParent(current *dagNode, nodeMap map[string]*dagNode, visited map[string]bool) *dagNode {
	nextID := current.parentID
	if nextID == "" {
		nextID = current.entry.LogicalParentUUID
	}
	if nextID == "" {
		return nil
	}
	next, ok := nodeMap[nextID]
	if ok {
		return next
	}
	if current.entry.LogicalParentUUID == "" {
		return nil
	}
	return findFallbackParent(current.lineIndex, nodeMap, visited)
}

// conversationTypes are message types that count toward branch length.
var conversationTypes = map[string]bool{
	"user":      true,
	"assistant": true,
}

// walkBranchLength counts conversation messages (user/assistant) from
// tip to root. Used for branch selection tiebreaking.
func walkBranchLength(tipUUID string, nodeMap map[string]*dagNode) int {
	count := 0
	visited := make(map[string]bool)
	currentID := tipUUID

	for currentID != "" {
		if visited[currentID] {
			break
		}
		visited[currentID] = true
		node, ok := nodeMap[currentID]
		if !ok {
			break
		}
		if conversationTypes[node.entry.Type] {
			count++
		}
		currentID = nextBranchNodeID(node, nodeMap, visited)
	}
	return count
}

func nextBranchNodeID(node *dagNode, nodeMap map[string]*dagNode, visited map[string]bool) string {
	nextID := node.parentID
	if nextID == "" {
		nextID = node.entry.LogicalParentUUID
	}
	if nextID == "" || nodeMap[nextID] != nil || node.entry.LogicalParentUUID == "" {
		return nextID
	}
	fallback := findFallbackParent(node.lineIndex, nodeMap, visited)
	if fallback == nil {
		return ""
	}
	return fallback.uuid
}

// findFallbackParent returns the node with the highest lineIndex before
// beforeIdx that hasn't been visited. Used when a compact_boundary's
// logicalParentUuid doesn't exist in this session file.
func findFallbackParent(beforeIdx int, nodeMap map[string]*dagNode, visited map[string]bool) *dagNode {
	var best *dagNode
	for _, n := range nodeMap {
		if n.lineIndex >= beforeIdx || visited[n.uuid] {
			continue
		}
		if best == nil || n.lineIndex > best.lineIndex {
			best = n
		}
	}
	return best
}

// collectAllToolResultIDs scans all entries for tool_result blocks and
// returns a set of their tool_use_id references. This scans the entire
// session (not just active branch) because parallel tool calls can
// produce results on sibling branches.
func collectAllToolResultIDs(entries []*Entry) map[string]bool {
	ids := make(map[string]bool)
	for _, e := range entries {
		// Top-level tool_result entries carry the tool_use_id directly.
		if e.ToolUseID != "" && (e.Type == "result" || e.Type == "tool_result") {
			ids[e.ToolUseID] = true
		}
		// Also check nested content blocks.
		blocks := e.ContentBlocks()
		for _, b := range blocks {
			if b.Type == "tool_result" && b.ToolUseID != "" {
				ids[b.ToolUseID] = true
			}
		}
	}
	return ids
}

// findOrphanedToolUses returns tool_use IDs on the active branch that
// have no matching tool_result anywhere in the session.
func findOrphanedToolUses(activeBranch []*Entry, allToolResultIDs map[string]bool) map[string]bool {
	toolUseIDs := make(map[string]bool)
	for _, e := range activeBranch {
		blocks := e.ContentBlocks()
		for _, b := range blocks {
			if b.Type == "tool_use" && b.ID != "" {
				toolUseIDs[b.ID] = true
			}
		}
	}

	orphaned := make(map[string]bool)
	for id := range toolUseIDs {
		if !allToolResultIDs[id] {
			orphaned[id] = true
		}
	}
	if len(orphaned) == 0 {
		return nil
	}
	return orphaned
}
