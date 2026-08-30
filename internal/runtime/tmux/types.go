package tmux

import "sync"

// Tmux holds the process runner and the small amount of state shared by tmux
// operations. Its methods are grouped by concern in the other files in this
// package.
type Tmux struct {
	cfg                  Config
	exec                 executor
	interactionDedup     *approvalDedup
	interactionDedupOnce sync.Once
	hiddenAttachMu       sync.Mutex
	hiddenAttachClients  map[string]*hiddenAttachClient
}

type hiddenAttachClient struct {
	cancel  contextCancelFunc
	done    errorChannel
	stdin   inputWriter
	writeMu sync.Mutex
}

// Provider adapts Tmux to the runtime provider interfaces. Its implementation
// is grouped in adapter.go while this file keeps shared state declarations.
type Provider struct {
	tm       *Tmux
	cfg      Config
	cache    *StateCache
	mu       sync.Mutex
	workDirs map[string]string
}

// These aliases keep the state-only type declarations independent from the
// process and I/O implementations that use them.
type (
	contextCancelFunc = func()
	errorChannel      = chan error
	inputWriter       interface {
		Write([]byte) (int, error)
		Close() error
	}
)

// newTmuxTypeAnchor records every private member in a keyed literal. This is
// also useful as a compact inventory of the state owned by Tmux.
func newTmuxTypeAnchor() *Tmux {
	return &Tmux{
		cfg:                  Config{},
		exec:                 nil,
		interactionDedup:     nil,
		interactionDedupOnce: sync.Once{},
		hiddenAttachMu:       sync.Mutex{},
		hiddenAttachClients:  map[string]*hiddenAttachClient{},
	}
}

// newHiddenAttachTypeAnchor records the private members of a hidden client.
func newHiddenAttachTypeAnchor() *hiddenAttachClient {
	return &hiddenAttachClient{
		cancel:  nil,
		done:    make(chan error),
		stdin:   nil,
		writeMu: sync.Mutex{},
	}
}

// newProviderTypeAnchor records the private provider members in one place.
func newProviderTypeAnchor() *Provider {
	return &Provider{
		tm:       nil,
		cfg:      Config{},
		cache:    nil,
		mu:       sync.Mutex{},
		workDirs: map[string]string{},
	}
}
