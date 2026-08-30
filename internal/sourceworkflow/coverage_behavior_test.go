package sourceworkflow

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/citylayout"
)

func TestSourceNormalizationAndWorkflowMatching(t *testing.T) {
	if NormalizeSourceBeadID("  bead-1 \n") != "bead-1" {
		t.Fatal("NormalizeSourceBeadID did not trim whitespace")
	}
	if NormalizeSourceStoreRef("  rig:one \t") != "rig:one" {
		t.Fatal("NormalizeSourceStoreRef did not trim whitespace")
	}
	root := beads.Bead{Metadata: map[string]string{
		"gc.source_bead_id":       " bead-1 ",
		SourceStoreRefMetadataKey: " rig:one ",
	}}
	if !WorkflowMatchesSource(root, " bead-1 ", " rig:one ", "rig:two") {
		t.Fatal("WorkflowMatchesSource rejected normalized matching values")
	}
	if WorkflowMatchesSource(root, "bead-2", "rig:one", "rig:one") {
		t.Fatal("WorkflowMatchesSource accepted a different source bead")
	}
	if WorkflowMatchesSource(root, "bead-1", "rig:two", "rig:two") {
		t.Fatal("WorkflowMatchesSource accepted a different explicit store")
	}
	legacy := beads.Bead{Metadata: map[string]string{"gc.source_bead_id": "bead-1"}}
	if !WorkflowMatchesSource(legacy, "bead-1", " rig:one ", " rig:one ") {
		t.Fatal("legacy root did not match its owning store")
	}
	if WorkflowMatchesSource(legacy, "bead-1", "rig:one", "") {
		t.Fatal("legacy root matched without an owning store")
	}
	for _, root := range []beads.Bead{
		{Metadata: map[string]string{"gc.kind": " WORKFLOW "}},
		{Metadata: map[string]string{"gc.formula_contract": " GRAPH.V2 "}},
	} {
		if !IsWorkflowRoot(root) {
			t.Fatalf("IsWorkflowRoot(%#v) = false", root.Metadata)
		}
	}
	if IsWorkflowRoot(beads.Bead{Metadata: map[string]string{"gc.kind": "task"}}) {
		t.Fatal("IsWorkflowRoot accepted an ordinary bead")
	}
}

func TestListLiveRootsHandlesEmptyInputsErrorsAndOrdering(t *testing.T) {
	if roots, err := ListLiveRoots(nil, "source", "", ""); err != nil || roots != nil {
		t.Fatalf("nil store result = %#v, %v; want nil, nil", roots, err)
	}
	store := &sourceWorkflowStore{Store: beads.NewMemStore(), listErr: errors.New("list failed")}
	if roots, err := ListLiveRoots(store, "source", "", ""); !errors.Is(err, store.listErr) || roots != nil {
		t.Fatalf("list error result = %#v, %v", roots, err)
	}
	store.listErr = nil
	if roots, err := ListLiveRoots(store, "  ", "", ""); err != nil || roots != nil {
		t.Fatalf("empty source result = %#v, %v; want nil, nil", roots, err)
	}
	seed := []beads.Bead{
		{ID: "wf-z", Metadata: map[string]string{"gc.kind": "workflow", "gc.source_bead_id": "source"}},
		{ID: "wf-a", Metadata: map[string]string{"gc.formula_contract": "graph.v2", "gc.source_bead_id": "source"}},
		{ID: "note", Metadata: map[string]string{"gc.source_bead_id": "source"}},
	}
	store.Store = beads.NewMemStoreFrom(len(seed), seed, nil)
	roots, err := ListLiveRoots(store, " source ", "", "")
	if err != nil {
		t.Fatalf("ListLiveRoots: %v", err)
	}
	if len(roots) != 2 || roots[0].ID != "wf-a" || roots[1].ID != "wf-z" {
		t.Fatalf("roots = %#v, want sorted workflow roots", roots)
	}
}

func TestBlockingWorkflowIDsSortsAndSkipsEmptyIDs(t *testing.T) {
	got := BlockingWorkflowIDs([]beads.Bead{{ID: "wf-z"}, {ID: ""}, {ID: "wf-a"}, {ID: "wf-a"}})
	want := []string{"wf-a", "wf-a", "wf-z"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("BlockingWorkflowIDs = %#v, want %#v", got, want)
	}
	var nilConflict *ConflictError
	if got := nilConflict.Error(); got != "source workflow conflict" {
		t.Fatalf("nil-workflow error = %q", got)
	}
	if got := (&ConflictError{SourceBeadID: "source"}).Error(); got != "source bead source already has a live workflow" {
		t.Fatalf("empty-ID conflict error = %q", got)
	}
	if got := (&ConflictError{SourceBeadID: "source", WorkflowIDs: want}).Error(); got != "source bead source already has live workflow(s): wf-a,wf-a,wf-z" {
		t.Fatalf("conflict error = %q", got)
	}
}

func TestWithLockHandlesEmptySourceAndCallbackErrors(t *testing.T) {
	called := false
	wantErr := errors.New("callback failed")
	if err := WithLock(context.Background(), "", "", "", func() error {
		called = true
		return wantErr
	}); !errors.Is(err, wantErr) || !called {
		t.Fatalf("empty-source WithLock = %v, called=%v", err, called)
	}
	if err := WithLock(context.Background(), "", "", "source", func() error { return nil }); err == nil {
		t.Fatal("empty city path did not fail for a non-empty source")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := WithLock(ctx, t.TempDir(), "city", "source", func() error { t.Fatal("canceled callback ran"); return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled WithLock = %v, want context canceled", err)
	}
}

func TestLockIdentityCanonicalizesPathsAndScopeDefaults(t *testing.T) {
	city := t.TempDir()
	path, key, err := lockIdentity(city, "  ", "source")
	if err != nil {
		t.Fatalf("lockIdentity: %v", err)
	}
	canonicalCity, err := canonicalCityPath(city)
	if err != nil {
		t.Fatalf("canonicalCityPath: %v", err)
	}
	if key != canonicalCity+"\x00city\x00source" {
		t.Fatalf("key = %q, want city default and normalized source", key)
	}
	if filepath.Dir(path) != filepath.Join(citylayout.RuntimeDataDir(canonicalCity), "sling-source-locks") {
		t.Fatalf("lock path = %q, want city runtime lock directory", path)
	}
	if got := canonicalScopeRef("  ./relative/../scope  "); got != "scope" {
		t.Fatalf("canonicalScopeRef = %q, want scope", got)
	}
	if got := canonicalScopeRef(" "); got != "" {
		t.Fatalf("empty canonicalScopeRef = %q", got)
	}
	if _, err := canonicalCityPath("  "); err == nil {
		t.Fatal("empty canonicalCityPath did not fail")
	}
	resolvedDir := filepath.Join(t.TempDir(), "resolved")
	if err := os.MkdirAll(resolvedDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(resolvedDir, link); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	canonicalResolved, err := canonicalCityPath(resolvedDir)
	if err != nil {
		t.Fatalf("canonical resolved path: %v", err)
	}
	if got := canonicalScopeRef(link); got != canonicalResolved {
		t.Fatalf("canonical symlink scope = %q, want %q", got, canonicalResolved)
	}
	if got, err := canonicalCityPath(link); err != nil || got != canonicalResolved {
		t.Fatalf("canonical symlink city = %q, %v; want %q", got, err, canonicalResolved)
	}
}

func TestListWorkflowBeadsHandlesErrorsDeduplicationAndSorting(t *testing.T) {
	if beads, err := ListWorkflowBeads(nil, "root"); err != nil || beads != nil {
		t.Fatalf("nil store result = %#v, %v", beads, err)
	}
	store := &sourceWorkflowStore{Store: beads.NewMemStore(), getErr: errors.New("get failed")}
	if got, err := ListWorkflowBeads(store, "root"); !errors.Is(err, store.getErr) || got != nil {
		t.Fatalf("get error result = %#v, %v", got, err)
	}
	store.getErr = nil
	if got, err := ListWorkflowBeads(store, " "); err != nil || got != nil {
		t.Fatalf("empty root result = %#v, %v", got, err)
	}
	root := beads.Bead{ID: "root", Type: "task"}
	store.Store = beads.NewMemStoreFrom(1, []beads.Bead{root}, nil)
	store.listBeads = []beads.Bead{
		{ID: "child-z", Metadata: map[string]string{"gc.root_bead_id": "root"}},
		{ID: "root", Title: "replacement"},
		{ID: "child-a", Metadata: map[string]string{"gc.root_bead_id": "root"}},
	}
	got, err := ListWorkflowBeads(store, " root ")
	if err != nil {
		t.Fatalf("ListWorkflowBeads: %v", err)
	}
	if ids := []string{got[0].ID, got[1].ID, got[2].ID}; !reflect.DeepEqual(ids, []string{"child-a", "child-z", "root"}) {
		t.Fatalf("IDs = %#v, want sorted and deduplicated", ids)
	}
	store.listBeads = nil
	store.listErr = errors.New("list failed")
	if got, err := ListWorkflowBeads(store, "root"); !errors.Is(err, store.listErr) || got != nil {
		t.Fatalf("list error result = %#v, %v", got, err)
	}
}

func TestCloseWorkflowSubtreeUsesOutcomeAndSkipsClosedBeads(t *testing.T) {
	store := &sourceWorkflowStore{Store: beads.NewMemStore()}
	root := beads.Bead{ID: "root", Type: "task", Status: "open"}
	child := beads.Bead{ID: "child", Type: "task", Status: "closed", Metadata: map[string]string{"gc.root_bead_id": "root"}}
	open := beads.Bead{ID: "open", Type: "task", Status: "open", Metadata: map[string]string{"gc.root_bead_id": "root"}}
	store.Store = beads.NewMemStoreFrom(3, []beads.Bead{root, child, open}, nil)
	closed, err := CloseWorkflowSubtree(store, "root")
	if err != nil || closed != 2 {
		t.Fatalf("CloseWorkflowSubtree = %d, %v; want two", closed, err)
	}
	if !reflect.DeepEqual(store.closedIDs, []string{"open", "root"}) && !reflect.DeepEqual(store.closedIDs, []string{"root", "open"}) {
		t.Fatalf("closed IDs = %#v, want root and open", store.closedIDs)
	}
	if store.closedMetadata["gc.outcome"] != "skipped" {
		t.Fatalf("CloseAll metadata = %#v, want skipped outcome", store.closedMetadata)
	}
	closed, err = CloseWorkflowSubtree(store, "root")
	if err != nil || closed != 0 {
		t.Fatalf("second CloseWorkflowSubtree = %d, %v; want zero", closed, err)
	}
}

func TestWorkflowBeadDepthAndOpenIDsHandleMissingAndCycles(t *testing.T) {
	byID := map[string]beads.Bead{
		"root":  {ID: "root"},
		"child": {ID: "child", ParentID: "root"},
		"cycle": {ID: "cycle", ParentID: "cycle"},
	}
	memo := map[string]int{}
	if got := workflowBeadDepth("child", byID, memo); got != 1 {
		t.Fatalf("child depth = %d, want 1", got)
	}
	if got := workflowBeadDepth("missing", byID, memo); got != 0 {
		t.Fatalf("missing depth = %d, want 0", got)
	}
	if got := workflowBeadDepth("cycle", byID, memo); got != 0 {
		t.Fatalf("self-cycle depth = %d, want 0", got)
	}
	if got := openWorkflowBeadIDs([]beads.Bead{{ID: ""}, {ID: "closed", Status: "closed"}, {ID: "open", Status: "open"}}); !reflect.DeepEqual(got, []string{"open"}) {
		t.Fatalf("openWorkflowBeadIDs = %#v, want open", got)
	}
}

func TestSnapshotAndRestoreWorkflowBeads(t *testing.T) {
	store := &sourceWorkflowStore{Store: beads.NewMemStore()}
	seed := []beads.Bead{
		{ID: "root", Status: "open", Assignee: "agent", Metadata: map[string]string{"gc.outcome": "retry"}},
		{ID: "closed", Status: "closed", Metadata: map[string]string{"gc.root_bead_id": "root"}},
		{ID: "child", Status: "in_progress", Assignee: "worker", Metadata: map[string]string{"gc.root_bead_id": "root", "gc.outcome": "working"}},
	}
	store.Store = beads.NewMemStoreFrom(len(seed), seed, nil)
	snapshots, err := SnapshotOpenWorkflowBeads(store, "root")
	if err != nil || len(snapshots) != 2 {
		t.Fatalf("SnapshotOpenWorkflowBeads = %#v, %v; want two", snapshots, err)
	}
	if snapshots[0].ID != "child" || snapshots[1].ID != "root" {
		t.Fatalf("snapshots = %#v, want sorted child/root", snapshots)
	}
	if err := RestoreWorkflowBeads(store, append(snapshots, WorkflowBeadSnapshot{})); err != nil {
		t.Fatalf("RestoreWorkflowBeads: %v", err)
	}
	for _, snapshot := range snapshots {
		bead, err := store.Store.Get(snapshot.ID)
		if err != nil {
			t.Fatalf("Get(%s): %v", snapshot.ID, err)
		}
		if bead.Status != snapshot.Status || bead.Assignee != snapshot.Assignee || bead.Metadata["gc.outcome"] != snapshot.Outcome {
			t.Fatalf("restored %s = %#v, want status/assignee/outcome from %#v", snapshot.ID, bead, snapshot)
		}
	}
}

func TestRestoreWorkflowBeadsJoinsUpdateAndMetadataErrors(t *testing.T) {
	store := &sourceWorkflowStore{
		Store: beads.NewMemStoreFrom(1, []beads.Bead{{ID: "metadata", Status: "open"}}, nil),
		updateErrIDs: map[string]error{
			"update": errors.New("update failed"),
		},
		metadataErrIDs: map[string]error{
			"metadata": errors.New("metadata failed"),
		},
	}
	err := RestoreWorkflowBeads(store, []WorkflowBeadSnapshot{{ID: "update", Status: "open"}, {ID: "metadata", Status: "open"}})
	if err == nil || !stringsContainsAll(err.Error(), []string{"restore bead update", "update failed", "restore bead metadata", "metadata failed"}) {
		t.Fatalf("RestoreWorkflowBeads error = %v, want both failures", err)
	}
}

func stringsContainsAll(value string, parts []string) bool {
	for _, part := range parts {
		if !strings.Contains(value, part) {
			return false
		}
	}
	return true
}

type sourceWorkflowStore struct {
	beads.Store
	listErr        error
	getErr         error
	listBeads      []beads.Bead
	closeErr       error
	closedIDs      []string
	closedMetadata map[string]string
	updateErrIDs   map[string]error
	metadataErrIDs map[string]error
}

func (s *sourceWorkflowStore) List(query beads.ListQuery) ([]beads.Bead, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	if s.listBeads != nil {
		return append([]beads.Bead(nil), s.listBeads...), nil
	}
	return s.Store.List(query)
}

func (s *sourceWorkflowStore) Get(id string) (beads.Bead, error) {
	if s.getErr != nil {
		return beads.Bead{}, s.getErr
	}
	return s.Store.Get(id)
}

func (s *sourceWorkflowStore) CloseAll(ids []string, metadata map[string]string) (int, error) {
	s.closedIDs = append([]string(nil), ids...)
	s.closedMetadata = map[string]string{}
	for key, value := range metadata {
		s.closedMetadata[key] = value
	}
	if s.closeErr != nil {
		return 0, s.closeErr
	}
	return s.Store.CloseAll(ids, metadata)
}

func (s *sourceWorkflowStore) Update(id string, opts beads.UpdateOpts) error {
	if err := s.updateErrIDs[id]; err != nil {
		return err
	}
	return s.Store.Update(id, opts)
}

func (s *sourceWorkflowStore) SetMetadata(id, key, value string) error {
	if err := s.metadataErrIDs[id]; err != nil {
		return err
	}
	return s.Store.SetMetadata(id, key, value)
}
