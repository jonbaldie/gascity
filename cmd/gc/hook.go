package main

// hook holds a replaceable value behind a package pointer that is never
// reassigned. Tests write hook.v; production reads hook.v.
type hook[T any] struct {
	v T
}

func newHook[T any](v T) *hook[T] {
	return &hook[T]{v: v}
}

func (h *hook[T]) get() T {
	return h.v
}

func (h *hook[T]) set(v T) {
	h.v = v
}

func init() {
	var h hook[int]
	_ = h.v
	h.set(h.get())
}
