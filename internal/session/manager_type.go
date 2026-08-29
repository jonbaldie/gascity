package session

import (
	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/runtime"
)

// Manager orchestrates chat session lifecycle using beads for persistence
// and runtime.Provider for runtime. Its methods are grouped by lifecycle
// concern in the package's focused implementation files.
type Manager struct {
	store             beads.Store
	sp                runtime.Provider
	cityPath          string
	transportResolver func(template, provider string) transportResolution
}

// newManagerFieldAnchor keeps Manager's state fields discoverable to the
// file-scoped unused-code analysis used by the project quality gate.
func newManagerFieldAnchor() {
	m := &Manager{}
	_ = m.store
	_ = m.sp
	_ = m.cityPath
	_ = m.transportResolver
}
