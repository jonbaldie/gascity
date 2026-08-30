package convoy

import (
	"errors"
	"testing"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/events"
)

type convoyStoreStub struct {
	beads.Store
	createErr   error
	getErr      error
	updateErr   error
	closeErr    error
	listErr     error
	metadataErr error
}

func (s *convoyStoreStub) Create(b beads.Bead) (beads.Bead, error) {
	if s.createErr != nil {
		return beads.Bead{}, s.createErr
	}
	return s.Store.Create(b)
}

func (s *convoyStoreStub) Get(id string) (beads.Bead, error) {
	if s.getErr != nil {
		return beads.Bead{}, s.getErr
	}
	return s.Store.Get(id)
}

func (s *convoyStoreStub) Update(id string, opts beads.UpdateOpts) error {
	if s.updateErr != nil {
		return s.updateErr
	}
	return s.Store.Update(id, opts)
}

func (s *convoyStoreStub) Close(id string) error {
	if s.closeErr != nil {
		return s.closeErr
	}
	return s.Store.Close(id)
}

func (s *convoyStoreStub) List(query beads.ListQuery) ([]beads.Bead, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	return s.Store.List(query)
}

func (s *convoyStoreStub) SetMetadata(id, key, value string) error {
	if s.metadataErr != nil {
		return s.metadataErr
	}
	return s.Store.SetMetadata(id, key, value)
}

func testConvoyDeps(store beads.Store) ConvoyDeps {
	return ConvoyDeps{
		Cfg: &config.City{},
		GetStore: func(_ string) (beads.Store, error) {
			return store, nil
		},
		FindStore: func(_ string) (beads.Store, error) {
			return store, nil
		},
		Recorder: events.NewFake(),
	}
}

func TestConvoyCreateOps(t *testing.T) {
	store := beads.NewMemStore()
	deps := testConvoyDeps(store)

	result, err := ConvoyCreate(deps, store, ConvoyCreateInput{
		Title:  "my convoy",
		Labels: []string{"release"},
		Fields: ConvoyFields{
			Owner:  "mayor",
			Target: "main",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.Convoy.Title != "my convoy" {
		t.Errorf("title = %q, want %q", result.Convoy.Title, "my convoy")
	}
	if result.Convoy.Type != "convoy" {
		t.Errorf("type = %q, want convoy", result.Convoy.Type)
	}
	if len(result.Convoy.Labels) != 1 || result.Convoy.Labels[0] != "release" {
		t.Errorf("labels = %v, want [release]", result.Convoy.Labels)
	}
	// Verify metadata was applied.
	got, err := store.Get(result.Convoy.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Metadata["convoy.owner"] != "mayor" {
		t.Errorf("owner = %q, want mayor", got.Metadata["convoy.owner"])
	}

	// Verify event was emitted.
	fake := deps.Recorder.(*events.Fake)
	if len(fake.Events) != 1 {
		t.Fatalf("events = %d, want 1", len(fake.Events))
	}
	if fake.Events[0].Type != events.ConvoyCreated || fake.Events[0].Subject != result.Convoy.ID {
		t.Errorf("event = %#v, want ConvoyCreated for %s", fake.Events[0], result.Convoy.ID)
	}
}

func TestConvoyCreateErrors(t *testing.T) {
	createErr := errors.New("create failed")
	store := &convoyStoreStub{Store: beads.NewMemStore(), createErr: createErr}
	_, err := ConvoyCreate(testConvoyDeps(store), store, ConvoyCreateInput{Title: "broken"})
	if !errors.Is(err, createErr) {
		t.Fatalf("error = %v, want create error", err)
	}

	store = &convoyStoreStub{Store: beads.NewMemStore()}
	_, err = ConvoyCreate(testConvoyDeps(store), store, ConvoyCreateInput{
		Title: "partly linked",
		Items: []string{"missing"},
	})
	if err == nil {
		t.Fatal("expected linking error")
	}
}

func TestConvoyCreateWithItemsOps(t *testing.T) {
	store := beads.NewMemStore()
	deps := testConvoyDeps(store)

	// Create child beads first.
	b1, _ := store.Create(beads.Bead{Title: "task 1"})
	b2, _ := store.Create(beads.Bead{Title: "task 2"})

	result, err := ConvoyCreate(deps, store, ConvoyCreateInput{
		Title: "linked convoy",
		Items: []string{b1.ID, b2.ID},
	})
	if err != nil {
		t.Fatal(err)
	}
	if result.LinkedCount != 2 {
		t.Errorf("linked = %d, want 2", result.LinkedCount)
	}

	// Verify children are linked.
	child1, _ := store.Get(b1.ID)
	if child1.ParentID != result.Convoy.ID {
		t.Errorf("child1 parent = %q, want %q", child1.ParentID, result.Convoy.ID)
	}
}

func TestConvoyProgressOps(t *testing.T) {
	store := beads.NewMemStore()
	deps := testConvoyDeps(store)

	convoy, _ := store.Create(beads.Bead{Title: "test", Type: "convoy"})
	b1, _ := store.Create(beads.Bead{Title: "task 1", ParentID: convoy.ID})
	if _, err := store.Create(beads.Bead{Title: "task 2", ParentID: convoy.ID}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(b1.ID); err != nil {
		t.Fatal(err)
	}

	progress, err := ConvoyProgress(deps, store, convoy.ID)
	if err != nil {
		t.Fatal(err)
	}
	if progress.Total != 2 {
		t.Errorf("total = %d, want 2", progress.Total)
	}
	if progress.Closed != 1 {
		t.Errorf("closed = %d, want 1", progress.Closed)
	}
	if progress.Complete {
		t.Error("expected not complete")
	}
}

func TestConvoyProgressCompleteOps(t *testing.T) {
	store := beads.NewMemStore()
	deps := testConvoyDeps(store)

	convoy, _ := store.Create(beads.Bead{Title: "test", Type: "convoy"})
	b1, _ := store.Create(beads.Bead{Title: "task 1", ParentID: convoy.ID})
	if err := store.Close(b1.ID); err != nil {
		t.Fatal(err)
	}

	progress, err := ConvoyProgress(deps, store, convoy.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !progress.Complete {
		t.Error("expected complete")
	}
}

func TestConvoyProgressEmptyIsIncomplete(t *testing.T) {
	store := beads.NewMemStore()
	convoy, err := store.Create(beads.Bead{Title: "empty", Type: "convoy"})
	if err != nil {
		t.Fatal(err)
	}

	progress, err := ConvoyProgress(testConvoyDeps(store), store, convoy.ID)
	if err != nil {
		t.Fatal(err)
	}
	if progress.Complete {
		t.Fatal("empty convoy should not be complete")
	}
}

func TestConvoyProgressErrors(t *testing.T) {
	getErr := errors.New("get failed")
	store := &convoyStoreStub{Store: beads.NewMemStore(), getErr: getErr}
	_, err := ConvoyProgress(testConvoyDeps(store), store, "convoy")
	if !errors.Is(err, getErr) {
		t.Fatalf("error = %v, want get error", err)
	}

	base := beads.NewMemStore()
	convoy, err := base.Create(beads.Bead{Title: "list error", Type: "convoy"})
	if err != nil {
		t.Fatal(err)
	}
	listErr := errors.New("list failed")
	store = &convoyStoreStub{Store: base, listErr: listErr}
	_, err = ConvoyProgress(testConvoyDeps(store), store, convoy.ID)
	if !errors.Is(err, listErr) {
		t.Fatalf("error = %v, want list error", err)
	}
}

func TestConvoyAddItemsOps(t *testing.T) {
	store := beads.NewMemStore()
	deps := testConvoyDeps(store)

	convoy, _ := store.Create(beads.Bead{Title: "test", Type: "convoy"})
	b1, _ := store.Create(beads.Bead{Title: "task 1"})

	err := ConvoyAddItems(deps, store, convoy.ID, []string{b1.ID})
	if err != nil {
		t.Fatal(err)
	}

	child, _ := store.Get(b1.ID)
	if child.ParentID != convoy.ID {
		t.Errorf("parent = %q, want %q", child.ParentID, convoy.ID)
	}
}

func TestConvoyAddItemsErrors(t *testing.T) {
	store := beads.NewMemStore()
	deps := testConvoyDeps(store)
	if err := ConvoyAddItems(deps, store, "missing", nil); err == nil {
		t.Fatal("expected missing convoy error")
	}

	nonConvoy, err := store.Create(beads.Bead{Title: "task"})
	if err != nil {
		t.Fatal(err)
	}
	if err := ConvoyAddItems(deps, store, nonConvoy.ID, nil); err == nil {
		t.Fatal("expected non-convoy error")
	}

	convoy, err := store.Create(beads.Bead{Title: "convoy", Type: "convoy"})
	if err != nil {
		t.Fatal(err)
	}
	if err := ConvoyAddItems(deps, store, convoy.ID, []string{"missing"}); err == nil {
		t.Fatal("expected item linking error")
	}
}

func TestConvoyCloseOps(t *testing.T) {
	store := beads.NewMemStore()
	deps := testConvoyDeps(store)

	convoy, _ := store.Create(beads.Bead{Title: "test", Type: "convoy"})

	err := ConvoyClose(deps, store, convoy.ID)
	if err != nil {
		t.Fatal(err)
	}

	got, _ := store.Get(convoy.ID)
	if got.Status != "closed" {
		t.Errorf("status = %q, want closed", got.Status)
	}

	// Verify event was emitted.
	fake := deps.Recorder.(*events.Fake)
	found := false
	for _, e := range fake.Events {
		if e.Type == events.ConvoyClosed && e.Subject == convoy.ID {
			found = true
		}
	}
	if !found {
		t.Error("expected ConvoyClosed event to be emitted")
	}
}

func TestConvoyCloseNotFoundOps(t *testing.T) {
	store := beads.NewMemStore()
	deps := testConvoyDeps(store)

	err := ConvoyClose(deps, store, "nonexistent")
	if err == nil {
		t.Error("expected error for nonexistent convoy")
	}
}

func TestConvoyCloseCloseError(t *testing.T) {
	base := beads.NewMemStore()
	convoy, err := base.Create(beads.Bead{Title: "close error", Type: "convoy"})
	if err != nil {
		t.Fatal(err)
	}
	closeErr := errors.New("close failed")
	store := &convoyStoreStub{Store: base, closeErr: closeErr}
	if err := ConvoyClose(testConvoyDeps(store), store, convoy.ID); !errors.Is(err, closeErr) {
		t.Fatalf("error = %v, want close error", err)
	}
}
