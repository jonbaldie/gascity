package api

import (
	"github.com/gastownhall/gascity/internal/beads"
)

func (s *cachedOnlyOrderHistoryStore) CachedList(query beads.ListQuery) ([]beads.Bead, bool) {
	return beads.ApplyListQuery(s.cached, query), s.cacheOK
}

func (s *cachedOnlyOrderHistoryStore) List(query beads.ListQuery) ([]beads.Bead, error) {
	if query.IncludeClosed {
		s.includeClosedListCalls++
	}
	return s.Store.List(query)
}
