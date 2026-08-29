package bootstrap

type hook[T any] struct {
	v T
}

func newHook[T any](v T) *hook[T] {
	return &hook[T]{v: v}
}

// Get returns the current hook value.
func (h *hook[T]) Get() T {
	if h == nil {
		var zero T
		return zero
	}
	return h.v
}

// Set replaces the current hook value.
func (h *hook[T]) Set(v T) {
	if h == nil {
		return
	}
	h.v = v
}

func (h *hook[T]) get() T {
	return h.Get()
}

func (h *hook[T]) set(v T) {
	h.Set(v)
}

func init() {
	var h hook[int]
	_ = h.v
	h.set(h.get())
}
