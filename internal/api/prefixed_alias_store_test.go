package api

import (
	"strings"

	"github.com/gastownhall/gascity/internal/beads"
)

func (s *prefixedAliasStore) aliasToBase(id string) string {
	if strings.HasPrefix(id, s.prefix) {
		return "gc" + strings.TrimPrefix(id, s.prefix)
	}
	return id
}

func (s *prefixedAliasStore) baseToAlias(id string) string {
	if strings.HasPrefix(id, "gc") {
		return s.prefix + strings.TrimPrefix(id, "gc")
	}
	return id
}

func (s *prefixedAliasStore) beadToAlias(b beads.Bead) beads.Bead {
	b.ID = s.baseToAlias(b.ID)
	if b.ParentID != "" {
		b.ParentID = s.baseToAlias(b.ParentID)
	}
	if len(b.Needs) > 0 {
		needs := make([]string, 0, len(b.Needs))
		for _, need := range b.Needs {
			depType, depID, ok := strings.Cut(need, ":")
			if ok && depType != "" && depID != "" {
				needs = append(needs, depType+":"+s.baseToAlias(depID))
				continue
			}
			needs = append(needs, s.baseToAlias(need))
		}
		b.Needs = needs
	}
	return b
}

func (s *prefixedAliasStore) depToAlias(dep beads.Dep) beads.Dep {
	dep.IssueID = s.baseToAlias(dep.IssueID)
	dep.DependsOnID = s.baseToAlias(dep.DependsOnID)
	return dep
}

func (s *prefixedAliasStore) Create(b beads.Bead) (beads.Bead, error) {
	if b.ParentID != "" {
		b.ParentID = s.aliasToBase(b.ParentID)
	}
	if len(b.Needs) > 0 {
		needs := make([]string, 0, len(b.Needs))
		for _, need := range b.Needs {
			depType, depID, ok := strings.Cut(need, ":")
			if ok && depType != "" && depID != "" {
				needs = append(needs, depType+":"+s.aliasToBase(depID))
				continue
			}
			needs = append(needs, s.aliasToBase(need))
		}
		b.Needs = needs
	}
	created, err := s.base.Create(b)
	if err != nil {
		return beads.Bead{}, err
	}
	return s.beadToAlias(created), nil
}

func (s *prefixedAliasStore) Get(id string) (beads.Bead, error) {
	s.getCalls++
	b, err := s.base.Get(s.aliasToBase(id))
	if err != nil {
		return beads.Bead{}, err
	}
	return s.beadToAlias(b), nil
}

func (s *prefixedAliasStore) Update(id string, opts beads.UpdateOpts) error {
	s.updateCalls++
	if opts.ParentID != nil {
		parentID := s.aliasToBase(*opts.ParentID)
		opts.ParentID = &parentID
	}
	return s.base.Update(s.aliasToBase(id), opts)
}

func (s *prefixedAliasStore) Close(id string) error {
	s.closeCalls++
	return s.base.Close(s.aliasToBase(id))
}

func (s *prefixedAliasStore) CloseAll(ids []string, metadata map[string]string) (int, error) {
	mapped := make([]string, 0, len(ids))
	for _, id := range ids {
		mapped = append(mapped, s.aliasToBase(id))
	}
	return s.base.CloseAll(mapped, metadata)
}

func (s *prefixedAliasStore) ListOpen(status ...string) ([]beads.Bead, error) {
	items, err := s.base.ListOpen(status...)
	if err != nil {
		return nil, err
	}
	out := make([]beads.Bead, 0, len(items))
	for _, item := range items {
		out = append(out, s.beadToAlias(item))
	}
	return out, nil
}

func (s *prefixedAliasStore) List(query beads.ListQuery) ([]beads.Bead, error) {
	if query.ParentID != "" {
		s.childrenCalls++
		query.ParentID = s.aliasToBase(query.ParentID)
	}
	if len(query.Metadata) > 0 {
		filters := make(map[string]string, len(query.Metadata))
		for k, v := range query.Metadata {
			switch k {
			case "gc.root_bead_id", "gc.workflow_id", "gc.source_bead_id":
				filters[k] = s.aliasToBase(v)
			default:
				filters[k] = v
			}
		}
		query.Metadata = filters
	}
	items, err := s.base.List(query)
	if err != nil {
		return nil, err
	}
	out := make([]beads.Bead, 0, len(items))
	for _, item := range items {
		out = append(out, s.beadToAlias(item))
	}
	return out, nil
}

func (s *prefixedAliasStore) Ready() ([]beads.Bead, error) {
	items, err := s.base.Ready()
	if err != nil {
		return nil, err
	}
	out := make([]beads.Bead, 0, len(items))
	for _, item := range items {
		out = append(out, s.beadToAlias(item))
	}
	return out, nil
}

func (s *prefixedAliasStore) Children(parentID string, opts ...beads.QueryOpt) ([]beads.Bead, error) {
	s.childrenCalls++
	items, err := s.base.Children(s.aliasToBase(parentID), opts...)
	if err != nil {
		return nil, err
	}
	out := make([]beads.Bead, 0, len(items))
	for _, item := range items {
		out = append(out, s.beadToAlias(item))
	}
	return out, nil
}

func (s *prefixedAliasStore) ListByLabel(label string, limit int, opts ...beads.QueryOpt) ([]beads.Bead, error) {
	items, err := s.base.ListByLabel(label, limit, opts...)
	if err != nil {
		return nil, err
	}
	out := make([]beads.Bead, 0, len(items))
	for _, item := range items {
		out = append(out, s.beadToAlias(item))
	}
	return out, nil
}

func (s *prefixedAliasStore) ListByAssignee(assignee, status string, limit int) ([]beads.Bead, error) {
	items, err := s.base.ListByAssignee(assignee, status, limit)
	if err != nil {
		return nil, err
	}
	out := make([]beads.Bead, 0, len(items))
	for _, item := range items {
		out = append(out, s.beadToAlias(item))
	}
	return out, nil
}

func (s *prefixedAliasStore) SetMetadata(id, key, value string) error {
	return s.base.SetMetadata(s.aliasToBase(id), key, value)
}

func (s *prefixedAliasStore) SetMetadataBatch(id string, kvs map[string]string) error {
	return s.base.SetMetadataBatch(s.aliasToBase(id), kvs)
}

func (s *prefixedAliasStore) Ping() error {
	return s.base.Ping()
}

func (s *prefixedAliasStore) DepAdd(issueID, dependsOnID, depType string) error {
	return s.base.DepAdd(s.aliasToBase(issueID), s.aliasToBase(dependsOnID), depType)
}

func (s *prefixedAliasStore) DepRemove(issueID, dependsOnID string) error {
	return s.base.DepRemove(s.aliasToBase(issueID), s.aliasToBase(dependsOnID))
}

func (s *prefixedAliasStore) DepList(id, direction string) ([]beads.Dep, error) {
	deps, err := s.base.DepList(s.aliasToBase(id), direction)
	if err != nil {
		return nil, err
	}
	out := make([]beads.Dep, 0, len(deps))
	for _, dep := range deps {
		out = append(out, s.depToAlias(dep))
	}
	return out, nil
}

func (s *prefixedAliasStore) ListByMetadata(filters map[string]string, limit int, opts ...beads.QueryOpt) ([]beads.Bead, error) {
	result, err := s.base.ListByMetadata(filters, limit, opts...)
	if err != nil {
		return nil, err
	}
	out := make([]beads.Bead, 0, len(result))
	for _, b := range result {
		out = append(out, s.beadToAlias(b))
	}
	return out, nil
}

func (s *prefixedAliasStore) Delete(id string) error {
	return s.base.Delete(s.aliasToBase(id))
}
