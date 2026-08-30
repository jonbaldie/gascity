package nudgequeue

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
)

func TestSortStateOrdersEveryQueueBucket(t *testing.T) {
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	state := State{
		Pending: []Item{
			itemWithSchedule("later", ItemSchedule{DeliverAfter: base.Add(time.Hour), CreatedAt: base}),
			itemWithSchedule("same-late", ItemSchedule{DeliverAfter: base, CreatedAt: base.Add(time.Minute)}),
			itemWithSchedule("same-b", ItemSchedule{DeliverAfter: base, CreatedAt: base}),
			itemWithSchedule("same-a", ItemSchedule{DeliverAfter: base, CreatedAt: base}),
			itemWithSchedule("earlier", ItemSchedule{DeliverAfter: base.Add(-time.Hour), CreatedAt: base}),
		},
		InFlight: []Item{
			itemWithLease("lease-late", base.Add(time.Hour), base),
			itemWithLease("claimed-late", base, base.Add(time.Minute)),
			itemWithLease("lease-same-b", base, base),
			itemWithLease("lease-same-a", base, base),
			itemWithLease("lease-early", base.Add(-time.Hour), base),
		},
		Dead: []Item{
			itemWithDead("dead-late", base.Add(time.Hour), base),
			itemWithDead("created-late", base, base.Add(time.Minute)),
			itemWithDead("dead-same-b", base, base),
			itemWithDead("dead-same-a", base, base),
			itemWithDead("dead-early", base.Add(-time.Hour), base),
		},
	}
	SortState(&state)
	if got, want := itemIDs(state.Pending), []string{"earlier", "same-a", "same-b", "same-late", "later"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("pending order = %v, want %v", got, want)
	}
	if got, want := itemIDs(state.InFlight), []string{"lease-early", "lease-same-a", "lease-same-b", "claimed-late", "lease-late"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("in-flight order = %v, want %v", got, want)
	}
	if got, want := itemIDs(state.Dead), []string{"dead-early", "dead-same-a", "dead-same-b", "created-late", "dead-late"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("dead order = %v, want %v", got, want)
	}

	// Equal keys must retain their input order. This also protects the strict
	// ordering contract of the comparator used by sort.SliceStable.
	state = State{Pending: []Item{
		{ID: "same", Message: "first", ItemSchedule: ItemSchedule{DeliverAfter: base, CreatedAt: base}},
		{ID: "same", Message: "second", ItemSchedule: ItemSchedule{DeliverAfter: base, CreatedAt: base}},
		{ID: "same", Message: "third", ItemSchedule: ItemSchedule{DeliverAfter: base, CreatedAt: base}},
	}}
	SortState(&state)
	if got, want := []string{state.Pending[0].Message, state.Pending[1].Message, state.Pending[2].Message}, []string{"first", "second", "third"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("equal-key pending order = %v, want %v", got, want)
	}
}

func itemWithSchedule(id string, schedule ItemSchedule) Item {
	return Item{ID: id, ItemSchedule: schedule}
}

func itemWithLease(id string, leaseUntil, claimedAt time.Time) Item {
	return Item{ID: id, LeaseUntil: leaseUntil, ClaimedAt: claimedAt}
}

func itemWithDead(id string, deadAt, createdAt time.Time) Item {
	return Item{ID: id, DeadAt: deadAt, ItemSchedule: ItemSchedule{CreatedAt: createdAt}}
}

func itemIDs(items []Item) []string {
	ids := make([]string, 0, len(items))
	for _, item := range items {
		ids = append(ids, item.ID)
	}
	return ids
}

func TestStatePathsAndLoadStateCases(t *testing.T) {
	city := t.TempDir()
	if got, want := StatePath(city), filepath.Join(city, ".gc", "nudges", "state.json"); got != want {
		t.Fatalf("StatePath = %q, want %q", got, want)
	}
	if got, want := LockPath(city), filepath.Join(city, ".gc", "nudges", "state.lock"); got != want {
		t.Fatalf("LockPath = %q, want %q", got, want)
	}
	if state, err := LoadState(city); err != nil || !reflect.DeepEqual(state, State{}) {
		t.Fatalf("LoadState missing = (%#v, %v), want zero state", state, err)
	}

	if err := os.MkdirAll(filepath.Dir(StatePath(city)), 0o755); err != nil {
		t.Fatalf("Mkdir state parent: %v", err)
	}
	if err := os.WriteFile(StatePath(city), nil, 0o644); err != nil {
		t.Fatalf("WriteFile empty state: %v", err)
	}
	if state, err := LoadState(city); err != nil || !reflect.DeepEqual(state, State{}) {
		t.Fatalf("LoadState empty = (%#v, %v), want zero state", state, err)
	}

	state := State{Pending: []Item{
		itemWithSchedule("b", ItemSchedule{DeliverAfter: time.Unix(2, 0)}),
		itemWithSchedule("a", ItemSchedule{DeliverAfter: time.Unix(1, 0)}),
	}}
	data := []byte(`{"pending":[{"id":"b","deliver_after":"1970-01-01T00:00:02Z"},{"id":"a","deliver_after":"1970-01-01T00:00:01Z"}]}`)
	if err := os.WriteFile(StatePath(city), data, 0o644); err != nil {
		t.Fatalf("WriteFile valid state: %v", err)
	}
	loaded, err := LoadState(city)
	if err != nil {
		t.Fatalf("LoadState valid: %v", err)
	}
	if got := itemIDs(loaded.Pending); !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Fatalf("LoadState sorted IDs = %v, want [a b]", got)
	}
	_ = state

	if err := os.WriteFile(StatePath(city), []byte("not json"), 0o644); err != nil {
		t.Fatalf("WriteFile malformed state: %v", err)
	}
	if _, err := LoadState(city); err == nil || !strings.Contains(err.Error(), "parse nudge queue") {
		t.Fatalf("LoadState malformed = %v, want parse error", err)
	} else {
		var syntaxErr *json.SyntaxError
		if !errors.As(err, &syntaxErr) {
			t.Fatalf("LoadState malformed error = %T %v, want wrapped JSON syntax error", err, err)
		}
	}

	if err := os.Remove(StatePath(city)); err != nil {
		t.Fatalf("Remove state file: %v", err)
	}
	if err := os.Mkdir(StatePath(city), 0o755); err != nil {
		t.Fatalf("Mkdir state path: %v", err)
	}
	if _, err := LoadState(city); err == nil || !strings.Contains(err.Error(), "read nudge queue") {
		t.Fatalf("LoadState directory = %v, want read error", err)
	} else {
		var pathErr *os.PathError
		if !errors.As(err, &pathErr) {
			t.Fatalf("LoadState directory error = %T %v, want wrapped path error", err, err)
		}
	}
}

func TestWithStatePersistsAndPropagatesCallbackErrors(t *testing.T) {
	city := t.TempDir()
	if err := WithState(city, func(state *State) error {
		state.Pending = append(state.Pending, Item{ID: "nudge-1", Message: "hello"})
		return nil
	}); err != nil {
		t.Fatalf("WithState persist: %v", err)
	}
	loaded, err := LoadState(city)
	if err != nil || len(loaded.Pending) != 1 || loaded.Pending[0].ID != "nudge-1" {
		t.Fatalf("persisted state = (%#v, %v), want one pending item", loaded, err)
	}

	sentinel := errors.New("callback failed")
	if err := WithState(city, func(*State) error { return sentinel }); !errors.Is(err, sentinel) {
		t.Fatalf("WithState callback error = %v, want sentinel", err)
	}
	loaded, err = LoadState(city)
	if err != nil || len(loaded.Pending) != 1 {
		t.Fatalf("callback error changed state = (%#v, %v), want prior state", loaded, err)
	}

	blocker := filepath.Join(t.TempDir(), "city-file")
	if err := os.WriteFile(blocker, []byte("file"), 0o644); err != nil {
		t.Fatalf("WriteFile city blocker: %v", err)
	}
	if err := WithState(blocker, func(*State) error { return nil }); err == nil || !strings.Contains(err.Error(), "creating nudge queue dir") {
		t.Fatalf("WithState blocked city = %v, want directory error", err)
	} else {
		var pathErr *os.PathError
		if !errors.As(err, &pathErr) {
			t.Fatalf("WithState blocked city error = %T %v, want wrapped path error", err, err)
		}
	}
}

func TestWithStatePropagatesLockLoadAndWriteErrors(t *testing.T) {
	t.Run("lock open", func(t *testing.T) {
		city := t.TempDir()
		if err := os.MkdirAll(filepath.Dir(LockPath(city)), 0o755); err != nil {
			t.Fatalf("Mkdir lock parent: %v", err)
		}
		if err := os.Mkdir(LockPath(city), 0o755); err != nil {
			t.Fatalf("Mkdir lock path: %v", err)
		}
		err := WithState(city, func(*State) error { return nil })
		if err == nil || !strings.Contains(err.Error(), "opening nudge queue lock") {
			t.Fatalf("WithState lock directory = %v, want lock error", err)
		}
		var pathErr *os.PathError
		if !errors.As(err, &pathErr) {
			t.Fatalf("WithState lock directory error = %T %v, want wrapped path error", err, err)
		}
	})

	t.Run("load state", func(t *testing.T) {
		city := t.TempDir()
		if err := os.MkdirAll(filepath.Dir(StatePath(city)), 0o755); err != nil {
			t.Fatalf("Mkdir state parent: %v", err)
		}
		if err := os.Mkdir(StatePath(city), 0o755); err != nil {
			t.Fatalf("Mkdir state path: %v", err)
		}
		err := WithState(city, func(*State) error { return nil })
		if err == nil || !strings.Contains(err.Error(), "read nudge queue") {
			t.Fatalf("WithState state directory = %v, want read error", err)
		}
		var pathErr *os.PathError
		if !errors.As(err, &pathErr) {
			t.Fatalf("WithState state directory error = %T %v, want wrapped path error", err, err)
		}
	})

	t.Run("atomic write", func(t *testing.T) {
		city := t.TempDir()
		err := WithState(city, func(*State) error {
			parent := filepath.Dir(StatePath(city))
			if err := os.RemoveAll(parent); err != nil {
				t.Fatalf("Remove state parent: %v", err)
			}
			if err := os.WriteFile(parent, []byte("not a directory"), 0o644); err != nil {
				t.Fatalf("Write state parent blocker: %v", err)
			}
			return nil
		})
		if err == nil || !strings.Contains(err.Error(), "write nudge queue") {
			t.Fatalf("WithState blocked atomic write = %v, want write error", err)
		}
		var pathErr *os.PathError
		if !errors.As(err, &pathErr) {
			t.Fatalf("WithState atomic write error = %T %v, want wrapped path error", err, err)
		}
	})
}

func TestWithdrawWaitNudgesRemovesQueueAndClosesBeads(t *testing.T) {
	city := t.TempDir()
	if err := WithState(city, func(state *State) error {
		state.Pending = []Item{{ID: "n1"}, {ID: "keep"}}
		state.InFlight = []Item{{ID: "n2"}}
		state.Dead = []Item{{ID: "dead"}}
		return nil
	}); err != nil {
		t.Fatalf("seed queue: %v", err)
	}
	store := beads.NewMemStore()
	for _, id := range []string{"n1", "n2", "keep", "dead"} {
		if _, err := store.Create(beads.Bead{Title: id, Labels: []string{"nudge:" + id}}); err != nil {
			t.Fatalf("create bead %q: %v", id, err)
		}
	}
	if err := WithdrawWaitNudges(store, city, []string{"", "n1", "n2", "n1", "unknown"}); err != nil {
		t.Fatalf("WithdrawWaitNudges: %v", err)
	}
	state, err := LoadState(city)
	if err != nil {
		t.Fatalf("LoadState after withdraw: %v", err)
	}
	if got := itemIDs(state.Pending); !reflect.DeepEqual(got, []string{"keep"}) {
		t.Fatalf("pending after withdraw = %v, want [keep]", got)
	}
	if len(state.InFlight) != 0 || len(state.Dead) != 1 {
		t.Fatalf("queue buckets after withdraw = in-flight %d dead %d, want 0 and 1", len(state.InFlight), len(state.Dead))
	}
	beadsAfter, err := store.List(beads.ListQuery{AllowScan: true})
	if err != nil {
		t.Fatalf("list beads after withdraw: %v", err)
	}
	for _, bead := range beadsAfter {
		if bead.ID == "" {
			continue
		}
		if bead.Title == "n1" || bead.Title == "n2" {
			if bead.Status != "closed" || bead.Metadata["state"] != "failed" || bead.Metadata["terminal_reason"] != "wait-canceled" || bead.Metadata["commit_boundary"] != "delivery-withdrawn" || bead.Metadata["terminal_at"] == "" {
				t.Fatalf("withdrawn bead %q = %#v, want terminal metadata", bead.Title, bead)
			}
		} else if bead.Status != "open" {
			t.Fatalf("unwithdrawn bead %q status = %q, want open", bead.Title, bead.Status)
		}
	}

	if err := WithdrawWaitNudges(nil, city, []string{"n1"}); err != nil {
		t.Fatalf("WithdrawWaitNudges nil store: %v", err)
	}
	if err := WithdrawWaitNudges(store, "", []string{"n1"}); err != nil {
		t.Fatalf("WithdrawWaitNudges empty city: %v", err)
	}
}

type nudgeStoreStub struct {
	beads.Store
	name          string
	listErr       error
	metadataErr   error
	closeErr      error
	listItems     []beads.Bead
	metadataCalls map[string]map[string]string
	closedIDs     []string
}

func (s *nudgeStoreStub) List(query beads.ListQuery) ([]beads.Bead, error) {
	if s.listErr != nil {
		return nil, s.listErr
	}
	if s.listItems != nil {
		return append([]beads.Bead(nil), s.listItems...), nil
	}
	return s.Store.List(query)
}

func (s *nudgeStoreStub) SetMetadataBatch(id string, metadata map[string]string) error {
	if s.metadataCalls == nil {
		s.metadataCalls = make(map[string]map[string]string)
	}
	copyMetadata := make(map[string]string, len(metadata))
	for key, value := range metadata {
		copyMetadata[key] = value
	}
	s.metadataCalls[id] = copyMetadata
	if s.metadataErr != nil {
		return s.metadataErr
	}
	return s.Store.SetMetadataBatch(id, metadata)
}

func (s *nudgeStoreStub) Close(id string) error {
	s.closedIDs = append(s.closedIDs, id)
	if s.closeErr != nil {
		return s.closeErr
	}
	return s.Store.Close(id)
}

func TestDedupeIDsAndWithdrawalShortCircuits(t *testing.T) {
	if got, want := dedupeIDs(nil), []string{}; !reflect.DeepEqual(got, want) {
		t.Fatalf("dedupeIDs(nil) = %v, want empty slice", got)
	}
	if got, want := dedupeIDs([]string{"", "a", "a", "b", ""}), []string{"a", "b"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("dedupeIDs duplicates = %v, want %v", got, want)
	}

	city := t.TempDir()
	if err := WithdrawWaitNudges(beads.NewMemStore(), city, []string{"", ""}); err != nil {
		t.Fatalf("WithdrawWaitNudges empty IDs: %v", err)
	}
	if _, err := os.Stat(StatePath(city)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("empty IDs created state path: stat error %v", err)
	}

	t.Chdir(t.TempDir())
	if err := WithdrawWaitNudges(beads.NewMemStore(), "", []string{"n1"}); err != nil {
		t.Fatalf("WithdrawWaitNudges empty city: %v", err)
	}
	if _, err := os.Stat(filepath.Join(".gc", "nudges", "state.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("empty city created state path: stat error %v", err)
	}

	sentinel := errors.New("list should not run")
	stub := &nudgeStoreStub{Store: beads.NewMemStore(), listErr: sentinel}
	if err := WithdrawWaitNudges(stub, t.TempDir(), []string{"unknown"}); err != nil {
		t.Fatalf("WithdrawWaitNudges unknown ID = %v, want nil", err)
	}

	city = t.TempDir()
	if err := WithState(city, func(state *State) error {
		state.Pending = []Item{{ID: "n1"}}
		return nil
	}); err != nil {
		t.Fatalf("seed nil-store queue: %v", err)
	}
	if err := WithdrawWaitNudges(nil, city, []string{"n1"}); err != nil {
		t.Fatalf("WithdrawWaitNudges nil store with removed item = %v, want nil", err)
	}
}

func TestMarkTerminalSkipsClosedAndWritesAllMetadata(t *testing.T) {
	base := beads.NewMemStore()
	open, err := base.Create(beads.Bead{Title: "open", Labels: []string{"nudge:n1"}})
	if err != nil {
		t.Fatalf("create open bead: %v", err)
	}
	closed, err := base.Create(beads.Bead{Title: "closed", Labels: []string{"nudge:n1"}})
	if err != nil {
		t.Fatalf("create closed bead: %v", err)
	}
	if err := base.Close(closed.ID); err != nil {
		t.Fatalf("close bead: %v", err)
	}
	stub := &nudgeStoreStub{
		Store:         base,
		listItems:     []beads.Bead{{ID: open.ID, Status: "open"}, {ID: closed.ID, Status: "closed"}},
		metadataCalls: make(map[string]map[string]string),
	}
	if err := markTerminal(stub, "n1", "2026-08-30T12:00:00Z"); err != nil {
		t.Fatalf("markTerminal: %v", err)
	}
	wantMetadata := map[string]string{
		"state":           "failed",
		"terminal_reason": "wait-canceled",
		"commit_boundary": "delivery-withdrawn",
		"terminal_at":     "2026-08-30T12:00:00Z",
	}
	if got := stub.metadataCalls[open.ID]; !reflect.DeepEqual(got, wantMetadata) {
		t.Fatalf("open metadata = %#v, want %#v", got, wantMetadata)
	}
	if _, ok := stub.metadataCalls[closed.ID]; ok {
		t.Fatalf("closed bead metadata was changed: %#v", stub.metadataCalls[closed.ID])
	}
	if got, want := stub.closedIDs, []string{open.ID}; !reflect.DeepEqual(got, want) {
		t.Fatalf("closed IDs = %v, want %v", got, want)
	}
}

func TestWithdrawWaitNudgesPropagatesQueueStateErrors(t *testing.T) {
	city := t.TempDir()
	if err := os.MkdirAll(filepath.Dir(StatePath(city)), 0o755); err != nil {
		t.Fatalf("Mkdir state parent: %v", err)
	}
	if err := os.Mkdir(StatePath(city), 0o755); err != nil {
		t.Fatalf("Mkdir state path: %v", err)
	}
	err := WithdrawWaitNudges(beads.NewMemStore(), city, []string{"n1"})
	if err == nil || !strings.Contains(err.Error(), "read nudge queue") {
		t.Fatalf("WithdrawWaitNudges state directory = %v, want read error", err)
	}
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) {
		t.Fatalf("WithdrawWaitNudges state error = %T %v, want wrapped path error", err, err)
	}
}

func TestWithdrawWaitNudgesPropagatesBeadErrors(t *testing.T) {
	sentinel := errors.New("store failed")
	for _, stub := range []*nudgeStoreStub{
		{name: "list", listErr: sentinel},
		{name: "metadata", metadataErr: sentinel},
		{name: "close", closeErr: sentinel},
	} {
		t.Run(stub.name, func(t *testing.T) {
			city := t.TempDir()
			if err := WithState(city, func(state *State) error {
				state.Pending = []Item{{ID: "n1"}}
				return nil
			}); err != nil {
				t.Fatalf("seed queue: %v", err)
			}
			base := beads.NewMemStore()
			if _, err := base.Create(beads.Bead{Title: "n1", Labels: []string{"nudge:n1"}}); err != nil {
				t.Fatalf("create bead: %v", err)
			}
			stub.Store = base
			if err := WithdrawWaitNudges(stub, city, []string{"n1"}); !errors.Is(err, sentinel) {
				t.Fatalf("WithdrawWaitNudges store error = %v, want sentinel", err)
			}
		})
	}
}
