package main

import (
	"fmt"

	"github.com/gastownhall/gascity/internal/beads"
)

func (f *closeFailStore) ListByLabel(label string, limit int, opts ...beads.QueryOpt) ([]beads.Bead, error) {
	f.listCalls++
	return f.Store.ListByLabel(label, limit, opts...)
}

func (f *closeFailStore) CloseAll(_ []string, _ map[string]string) (int, error) {
	return f.closeN, fmt.Errorf("close failed")
}
