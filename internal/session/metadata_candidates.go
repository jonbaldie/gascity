package session

import (
	"strings"

	"github.com/gastownhall/gascity/internal/beads"
)

// ExactMetadataSessionCandidates returns session beads matching any exact
// metadata filter. Each filter must contain exactly one key/value pair; empty
// filters are ignored. Results are deduplicated by bead ID in query order.
func ExactMetadataSessionCandidates(store beads.Store, includeClosed bool, filters ...map[string]string) ([]beads.Bead, error) {
	return exactMetadataSessionCandidates(store, includeClosed, "", filters...)
}

// ExactMetadataSessionCandidatesWithStatus returns session beads matching any
// exact metadata filter and the requested bead status.
func ExactMetadataSessionCandidatesWithStatus(store beads.Store, status string, filters ...map[string]string) ([]beads.Bead, error) {
	return exactMetadataSessionCandidates(store, false, strings.TrimSpace(status), filters...)
}

func exactMetadataSessionCandidates(store beads.Store, includeClosed bool, status string, filters ...map[string]string) ([]beads.Bead, error) {
	if store == nil {
		return nil, nil
	}
	seenQueries := make(map[string]bool, len(filters))
	seenBeads := make(map[string]bool)
	candidates := make([]beads.Bead, 0, len(filters))
	for _, filter := range filters {
		queryKey, query, ok := metadataCandidateQuery(filter, includeClosed, status)
		if !ok || seenQueries[queryKey] {
			continue
		}
		seenQueries[queryKey] = true
		items, err := store.List(query)
		if err != nil {
			return nil, err
		}
		candidates = appendMetadataCandidates(store, candidates, seenBeads, items)
	}
	return candidates, nil
}

func metadataCandidateQuery(filter map[string]string, includeClosed bool, status string) (string, beads.ListQuery, bool) {
	if len(filter) != 1 {
		return "", beads.ListQuery{}, false
	}
	for key, value := range filter {
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		if key == "" || value == "" {
			return "", beads.ListQuery{}, false
		}
		query := beads.ListQuery{Metadata: map[string]string{key: value}}
		if status != "" {
			query.Status = status
		} else {
			query.IncludeClosed = includeClosed
		}
		return key + "\x00" + value, query, true
	}
	return "", beads.ListQuery{}, false
}

func appendMetadataCandidates(store beads.Store, candidates []beads.Bead, seen map[string]bool, items []beads.Bead) []beads.Bead {
	for _, b := range items {
		if seen[b.ID] || !IsSessionBeadOrRepairable(b) {
			continue
		}
		RepairEmptyType(store, &b)
		seen[b.ID] = true
		candidates = append(candidates, b)
	}
	return candidates
}
