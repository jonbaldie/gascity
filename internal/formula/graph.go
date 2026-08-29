package formula

import "encoding/json"

// ApplyGraphControls applies graph control metadata to steps in the formula.
func ApplyGraphControls(f *Formula) {
	if f == nil {
		return
	}
	applyGraphControls(f, true)
}

// ApplyFragmentGraphControls applies graph control metadata to fragment steps in the formula.
func ApplyFragmentGraphControls(f *Formula) {
	if f == nil {
		return
	}
	applyGraphControls(f, false)
}

func applyGraphControls(f *Formula, includeWorkflowFinalize bool) {
	allSteps := collectGraphSteps(f.Steps)
	controls, scopeControlByStep := buildGraphControls(allSteps)
	rewriteGraphStepRefs(f.Steps, scopeControlByStep)
	f.Steps = append(f.Steps, controls...)
	if !includeWorkflowFinalize {
		return
	}
	appendWorkflowFinalize(f)
}

func buildGraphControls(allSteps []*Step) ([]*Step, map[string]string) {
	controls := make([]*Step, 0)
	scopeControlByStep := make(map[string]string)
	for _, step := range allSteps {
		if step == nil || step.OnComplete == nil {
			continue
		}
		controls = append(controls, newFanoutControl(step))
	}
	for _, step := range allSteps {
		if !needsScopeCheck(step) {
			continue
		}
		control := newScopeCheckControl(step)
		scopeControlByStep[step.ID] = control.ID
		controls = append(controls, control)
	}
	return controls, scopeControlByStep
}

func newFanoutControl(step *Step) *Step {
	if step.Metadata == nil {
		step.Metadata = make(map[string]string)
	}
	step.Metadata["gc.output_json_required"] = "true"
	controlMetadata := fanoutControlMetadata(step)
	return &Step{
		ID:           step.ID + "-fanout",
		Title:        "Expand fanout for " + step.Title,
		Type:         "task",
		Needs:        []string{step.ID},
		stepAdvanced: stepAdvanced{Metadata: controlMetadata},
	}
}

func fanoutControlMetadata(step *Step) map[string]string {
	controlMetadata := map[string]string{
		"gc.kind":        "fanout",
		"gc.control_for": step.ID,
		"gc.for_each":    step.OnComplete.ForEach,
		"gc.bond":        step.OnComplete.Bond,
		"gc.fanout_mode": "parallel",
	}
	if step.OnComplete.Sequential {
		controlMetadata["gc.fanout_mode"] = "sequential"
	}
	if len(step.OnComplete.Vars) > 0 {
		if data, err := json.Marshal(step.OnComplete.Vars); err == nil {
			controlMetadata["gc.bond_vars"] = string(data)
		}
	}
	copyGraphControlMetadata(step.Metadata, controlMetadata, []string{
		"gc.scope_ref", "gc.scope_role", "gc.on_fail", "gc.step_id", "gc.ralph_step_id", "gc.attempt",
	})
	return controlMetadata
}

func newScopeCheckControl(step *Step) *Step {
	controlID := step.ID + "-scope-check"
	controlMetadata := map[string]string{
		"gc.kind":        "scope-check",
		"gc.scope_ref":   step.Metadata["gc.scope_ref"],
		"gc.scope_role":  "control",
		"gc.control_for": step.ID,
	}
	copyGraphControlMetadata(step.Metadata, controlMetadata, []string{
		"gc.step_id", "gc.ralph_step_id", "gc.attempt", "gc.on_fail",
	})
	return &Step{
		ID:           controlID,
		Title:        "Finalize scope for " + step.Title,
		Type:         "task",
		Needs:        []string{step.ID},
		stepAdvanced: stepAdvanced{Metadata: controlMetadata},
	}
}

func copyGraphControlMetadata(source, target map[string]string, keys []string) {
	for _, key := range keys {
		if value := source[key]; value != "" {
			target[key] = value
		}
	}
}

func appendWorkflowFinalize(f *Formula) {
	sinks := graphSinkStepIDs(f.Steps)
	if len(sinks) == 0 {
		f.Steps = sortGraphSteps(f.Steps)
		return
	}
	f.Steps = append(f.Steps, &Step{
		ID:    "workflow-finalize",
		Title: "Finalize workflow",
		Type:  "task",
		Needs: sinks,
		stepAdvanced: stepAdvanced{Metadata: map[string]string{
			"gc.kind": "workflow-finalize",
		}},
	})
	f.Steps = sortGraphSteps(f.Steps)
}

func needsScopeCheck(step *Step) bool {
	if step == nil {
		return false
	}
	if step.Metadata["gc.scope_ref"] == "" {
		return false
	}
	if step.Metadata["gc.scope_role"] == "teardown" {
		return false
	}
	switch step.Metadata["gc.kind"] {
	case "scope", "scope-check", "workflow-finalize", "fanout", "check", "spec":
		return false
	default:
		return true
	}
}

func rewriteGraphRefs(in []string, replacements map[string]string) []string {
	if len(in) == 0 || len(replacements) == 0 {
		return in
	}
	out := make([]string, len(in))
	for i, id := range in {
		if replacement, ok := replacements[id]; ok {
			out[i] = replacement
			continue
		}
		out[i] = id
	}
	return out
}

func graphSinkStepIDs(steps []*Step) []string {
	allSteps := collectGraphSteps(steps)
	if len(allSteps) == 0 {
		return nil
	}
	referenced := make(map[string]struct{}, len(allSteps))
	for _, step := range allSteps {
		for _, id := range step.DependsOn {
			referenced[id] = struct{}{}
		}
		for _, id := range step.Needs {
			referenced[id] = struct{}{}
		}
	}

	sinks := make([]string, 0)
	for _, step := range allSteps {
		if isGraphSinkStep(step, referenced) {
			sinks = append(sinks, step.ID)
		}
	}
	return sinks
}

func isGraphSinkStep(step *Step, referenced map[string]struct{}) bool {
	if step == nil {
		return false
	}
	switch step.Metadata["gc.kind"] {
	case "workflow-finalize", "spec":
		return false
	case "scope":
		// Scope bodies are terminal latches even when referenced by teardown
		// steps. Workflow finalization must see their pass/fail outcome.
		return true
	}
	_, found := referenced[step.ID]
	return !found
}

func rewriteGraphStepRefs(steps []*Step, replacements map[string]string) {
	for _, step := range steps {
		if step == nil {
			continue
		}
		step.DependsOn = rewriteGraphRefs(step.DependsOn, replacements)
		step.Needs = rewriteGraphRefs(step.Needs, replacements)
		if len(step.Children) > 0 {
			rewriteGraphStepRefs(step.Children, replacements)
		}
	}
}

func collectGraphSteps(steps []*Step) []*Step {
	if len(steps) == 0 {
		return nil
	}
	var out []*Step
	var walk func([]*Step)
	walk = func(nodes []*Step) {
		for _, step := range nodes {
			if step == nil {
				continue
			}
			out = append(out, step)
			if len(step.Children) > 0 {
				walk(step.Children)
			}
		}
	}
	walk(steps)
	return out
}

func sortGraphSteps(steps []*Step) []*Step {
	if len(steps) <= 2 {
		return steps
	}

	root := steps[0]
	nonRoot := steps[1:]
	if len(nonRoot) <= 1 {
		return steps
	}

	indexByID, stepByID, indegree := indexGraphControlSteps(nonRoot)
	adj := graphControlStepAdjacency(nonRoot, indegree)
	ready := initialGraphControlReady(nonRoot, indegree, indexByID)

	ordered := make([]*Step, 0, len(steps))
	ordered = append(ordered, root)
	visited := make(map[string]bool, len(nonRoot))

	ordered, visited = drainGraphControlReady(ordered, ready, visited, stepByID, indegree, adj, indexByID)

	if len(ordered) == len(steps) {
		return ordered
	}

	// Fallback for unexpected cycles or malformed references: preserve any
	// remaining steps in their original order.
	for _, step := range nonRoot {
		if step == nil || visited[step.ID] {
			continue
		}
		ordered = append(ordered, step)
	}
	return ordered
}

func indexGraphControlSteps(steps []*Step) (map[string]int, map[string]*Step, map[string]int) {
	indexByID := make(map[string]int, len(steps))
	stepByID := make(map[string]*Step, len(steps))
	indegree := make(map[string]int, len(steps))
	for i, step := range steps {
		if step == nil {
			continue
		}
		indexByID[step.ID] = i
		stepByID[step.ID] = step
		indegree[step.ID] = 0
	}
	return indexByID, stepByID, indegree
}

func graphControlStepAdjacency(steps []*Step, indegree map[string]int) map[string][]string {
	adj := make(map[string][]string, len(steps))
	for _, step := range steps {
		if step == nil {
			continue
		}
		dependencies := append(append([]string{}, step.DependsOn...), step.Needs...)
		for _, depID := range dependencies {
			if _, ok := indegree[depID]; !ok {
				continue
			}
			indegree[step.ID]++
			adj[depID] = append(adj[depID], step.ID)
		}
	}
	return adj
}

func initialGraphControlReady(steps []*Step, indegree, indexByID map[string]int) []string {
	ready := make([]string, 0, len(steps))
	for _, step := range steps {
		if step == nil || indegree[step.ID] != 0 {
			continue
		}
		ready = insertGraphControlReady(ready, step.ID, indexByID)
	}
	return ready
}

func insertGraphControlReady(queue []string, id string, indexByID map[string]int) []string {
	insertAt := len(queue)
	for i, existing := range queue {
		if indexByID[id] < indexByID[existing] {
			insertAt = i
			break
		}
	}
	queue = append(queue, "")
	copy(queue[insertAt+1:], queue[insertAt:])
	queue[insertAt] = id
	return queue
}

func drainGraphControlReady(ordered []*Step, ready []string, visited map[string]bool, stepByID map[string]*Step, indegree map[string]int, adj map[string][]string, indexByID map[string]int) ([]*Step, map[string]bool) {
	readyCount := len(ready)
	for readyCount > 0 {
		id := ready[0]
		ready = ready[1:]
		readyCount--
		if visited[id] {
			continue
		}
		visited[id] = true
		ordered = append(ordered, stepByID[id])
		for _, next := range adj[id] {
			indegree[next]--
			if indegree[next] == 0 {
				ready = insertGraphControlReady(ready, next, indexByID)
				readyCount++
			}
		}
	}
	return ordered, visited
}
