package main

import (
	"github.com/gastownhall/gascity/internal/beads"
)

func (q *fakeChildQuerier) Get(id string) (beads.Bead, error) {
	if q.getErr != nil {
		return beads.Bead{}, q.getErr
	}
	b, ok := q.beadsByID[id]
	if !ok {
		return beads.Bead{}, beads.ErrNotFound
	}
	return b, nil
}

func (q *fakeChildQuerier) Children(parentID string, _ ...beads.QueryOpt) ([]beads.Bead, error) {
	if q.childrenErr != nil {
		return nil, q.childrenErr
	}
	return q.childrenOf[parentID], nil
}

func (q *fakeChildQuerier) List(query beads.ListQuery) ([]beads.Bead, error) {
	if query.ParentID == "" {
		return nil, beads.ErrQueryRequiresScan
	}
	children, err := q.Children(query.ParentID)
	if err != nil {
		return nil, err
	}
	normalized := make([]beads.Bead, len(children))
	copy(normalized, children)
	for i := range normalized {
		if normalized[i].ParentID == "" {
			normalized[i].ParentID = query.ParentID
		}
	}
	query.ParentID = ""
	return beads.ApplyListQuery(normalized, query), nil
}
