package workspacesvc

import "sync"

type workflowRegistry struct {
	mu        sync.RWMutex
	factories map[string]WorkflowFactory
}

var workflowFactories = sync.OnceValue(func() *workflowRegistry {
	return &workflowRegistry{factories: make(map[string]WorkflowFactory)}
})

// RegisterWorkflowContract registers a built-in workflow service contract.
func RegisterWorkflowContract(contract string, factory WorkflowFactory) {
	registry := workflowFactories()
	registry.mu.Lock()
	defer registry.mu.Unlock()
	registry.factories[contract] = factory
}

func lookupWorkflowContract(contract string) WorkflowFactory {
	registry := workflowFactories()
	registry.mu.RLock()
	defer registry.mu.RUnlock()
	return registry.factories[contract]
}
