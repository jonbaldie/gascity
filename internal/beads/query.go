package beads

import (
	"errors"
	"sort"
	"time"
)

// ErrQueryRequiresScan reports that a query would require an explicit scan.
// Callers must opt into that behavior with ListQuery.AllowScan.
var ErrQueryRequiresScan = errors.New("bead query requires scan")

// SortOrder controls optional result ordering for List queries.
type SortOrder string

// List query sort orders.
const (
	// SortDefault leaves store-defined ordering unchanged.
	SortDefault     SortOrder = ""
	SortCreatedAsc  SortOrder = "created_asc"
	SortCreatedDesc SortOrder = "created_desc"
)

// ListQuery describes a filtered bead lookup.
//
// Queries are conjunctive: every populated field must match. A zero-value query
// is rejected unless AllowScan is true.
type ListQuery struct {
	Status        string
	Type          string
	Label         string
	Assignee      string
	ParentID      string
	Metadata      map[string]string
	CreatedBefore time.Time
	Limit         int
	IncludeClosed bool
	AllowScan     bool
	// Live bypasses CachingStore and reads from the backing store. Other Store
	// implementations ignore it. Use it only for lifecycle gates that must
	// observe external mutations immediately.
	Live bool
	Sort SortOrder
}

// HasFilter reports whether the query includes at least one indexed selector.
func (q ListQuery) HasFilter() bool {
	return q.Status != "" ||
		q.Type != "" ||
		q.Label != "" ||
		q.Assignee != "" ||
		q.ParentID != "" ||
		len(q.Metadata) > 0 ||
		!q.CreatedBefore.IsZero()
}

// IncludesClosed reports whether the query may return closed beads.
func (q ListQuery) IncludesClosed() bool {
	return q.IncludeClosed || q.Status == "closed"
}

// Matches reports whether the bead satisfies the query.
func (q ListQuery) Matches(b Bead) bool {
	return q.matchesStatus(b) &&
		q.matchesType(b) &&
		q.matchesLabel(b) &&
		q.matchesAssignee(b) &&
		q.matchesParent(b) &&
		q.matchesMetadataFilter(b) &&
		q.matchesCreatedBefore(b)
}

func (q ListQuery) matchesStatus(b Bead) bool {
	if q.Status != "" {
		return b.Status == q.Status
	}
	return q.IncludeClosed || b.Status != "closed"
}

func (q ListQuery) matchesType(b Bead) bool {
	return q.Type == "" || b.Type == q.Type
}

func (q ListQuery) matchesLabel(b Bead) bool {
	return q.Label == "" || beadHasLabel(b, q.Label)
}

func (q ListQuery) matchesAssignee(b Bead) bool {
	return q.Assignee == "" || b.Assignee == q.Assignee
}

func (q ListQuery) matchesParent(b Bead) bool {
	return q.ParentID == "" || b.ParentID == q.ParentID
}

func (q ListQuery) matchesMetadataFilter(b Bead) bool {
	return len(q.Metadata) == 0 || matchesMetadata(b, q.Metadata)
}

func (q ListQuery) matchesCreatedBefore(b Bead) bool {
	return q.CreatedBefore.IsZero() || b.CreatedAt.Before(q.CreatedBefore)
}

func beadHasLabel(b Bead, want string) bool {
	for _, label := range b.Labels {
		if label == want {
			return true
		}
	}
	return false
}

// ApplyListQuery filters, sorts, and limits an in-memory bead slice.
func ApplyListQuery(items []Bead, q ListQuery) []Bead {
	filtered := make([]Bead, 0, len(items))
	for _, b := range items {
		if q.Matches(b) {
			filtered = append(filtered, b)
		}
	}
	sortBeadsForQuery(filtered, q.Sort)
	if q.Limit > 0 && len(filtered) > q.Limit {
		filtered = filtered[:q.Limit]
	}
	return filtered
}

func applyListQuery(items []Bead, q ListQuery) []Bead {
	return ApplyListQuery(items, q)
}

func sortBeadsForQuery(items []Bead, order SortOrder) {
	switch order {
	case SortCreatedAsc:
		sort.Slice(items, func(i, j int) bool {
			if items[i].CreatedAt.Equal(items[j].CreatedAt) {
				return items[i].ID < items[j].ID
			}
			return items[i].CreatedAt.Before(items[j].CreatedAt)
		})
	case SortCreatedDesc:
		sort.Slice(items, func(i, j int) bool {
			if items[i].CreatedAt.Equal(items[j].CreatedAt) {
				return items[i].ID > items[j].ID
			}
			return items[i].CreatedAt.After(items[j].CreatedAt)
		})
	}
}
