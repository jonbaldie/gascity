package orders

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
	"github.com/gastownhall/gascity/internal/fsys"
)

func TestFlatOrderFilenameHelpers(t *testing.T) {
	tests := []struct {
		name string
		flat bool
		trim string
		ok   bool
	}{
		{name: "canonical", flat: true, trim: "digest", ok: true},
		{name: "legacy", flat: true, trim: "digest", ok: true},
		{name: "empty stem", flat: true, trim: "", ok: true},
		{name: "directory", flat: false, trim: "", ok: false},
		{name: "other extension", flat: false, trim: "", ok: false},
	}
	filenames := map[string]string{
		"canonical":       "digest.toml",
		"legacy":          "digest.order.toml",
		"empty stem":      CanonicalFlatOrderSuffix,
		"directory":       "digest",
		"other extension": "digest.yaml",
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			name := filenames[tt.name]
			if got := IsFlatOrderFilename(name); got != tt.flat {
				t.Fatalf("IsFlatOrderFilename(%q) = %v, want %v", name, got, tt.flat)
			}
			got, ok := TrimFlatOrderFilename(name)
			if got != tt.trim || ok != tt.ok {
				t.Fatalf("TrimFlatOrderFilename(%q) = (%q, %v), want (%q, %v)", name, got, ok, tt.trim, tt.ok)
			}
		})
	}
}

func TestApplyOverridesUpdatesAllScopedFields(t *testing.T) {
	enabled := false
	trigger := "cron"
	interval := "5m"
	schedule := "* * * * *"
	check := "true"
	on := "bead.closed"
	pool := "workers"
	timeout := "90s"
	orders := []Order{
		{Name: "digest", Trigger: "manual"},
		{Name: "digest", Rig: "demo", Trigger: "manual"},
	}
	err := ApplyOverrides(orders, []Override{
		{
			Name: "digest", Rig: "demo", Enabled: &enabled, Trigger: &trigger,
			Interval: &interval, Schedule: &schedule, Check: &check, On: &on,
			Pool: &pool, Timeout: &timeout,
		},
	})
	if err != nil {
		t.Fatalf("ApplyOverrides: %v", err)
	}
	want := Order{
		Name: "digest", Rig: "demo", Enabled: &enabled, Trigger: trigger,
		Interval: interval, Schedule: schedule, Check: check, On: on,
		Pool: pool, Timeout: timeout,
	}
	if !reflect.DeepEqual(orders[1], want) {
		t.Fatalf("rig order after override = %#v, want %#v", orders[1], want)
	}
	if orders[0].Trigger != "manual" {
		t.Fatalf("city order was changed by rig override: %#v", orders[0])
	}
}

func TestApplyOverridesRejectsInvalidTargets(t *testing.T) {
	tests := []struct {
		name string
		ov   Override
		want string
	}{
		{name: "missing name", want: "name is required"},
		{name: "missing city order", ov: Override{Name: "missing"}, want: "order \"missing\" not found"},
		{name: "missing rig order", ov: Override{Name: "digest", Rig: "demo"}, want: "order \"digest\" (rig \"demo\") not found"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ApplyOverrides([]Order{{Name: "digest"}}, []Override{tt.ov})
			if err == nil || err.Error() != "orders.overrides[0]: "+tt.want {
				t.Fatalf("ApplyOverrides error = %v, want suffix %q", err, tt.want)
			}
		})
	}
}

type listErrorStore struct {
	beads.Store
	err error
}

func (s listErrorStore) List(beads.ListQuery) ([]beads.Bead, error) {
	return nil, s.err
}

func TestOrderRuntimeHelpersAcrossStores(t *testing.T) {
	first := beads.NewMemStore()
	second := beads.NewMemStore()
	firstRun, err := first.Create(beads.Bead{Title: "first", Labels: []string{"order-run:digest", "seq:4"}})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Millisecond)
	secondRun, err := second.Create(beads.Bead{Title: "second", Labels: []string{"order-run:digest", "seq:9"}})
	if err != nil {
		t.Fatal(err)
	}
	if !secondRun.CreatedAt.After(firstRun.CreatedAt) {
		t.Fatalf("test setup invalid: second run %s is not after first run %s", secondRun.CreatedAt, firstRun.CreatedAt)
	}
	last, err := LastRunAcrossStores(nil, first, second)("digest")
	if err != nil {
		t.Fatalf("LastRunAcrossStores: %v", err)
	}
	if !last.Equal(secondRun.CreatedAt) {
		t.Fatalf("last run = %s, want %s", last, secondRun.CreatedAt)
	}
	if got := CursorAcrossStores(nil, first, second)("digest"); got != 9 {
		t.Fatalf("CursorAcrossStores = %d, want 9", got)
	}
	if got, err := LastRunFuncForStore(nil)("digest"); err != nil || !got.IsZero() {
		t.Fatalf("nil LastRunFuncForStore = (%s, %v), want zero and nil", got, err)
	}
}

func TestOrderRuntimeHelpersReturnStoreErrors(t *testing.T) {
	want := errors.New("list failed")
	store := listErrorStore{err: want}
	if _, err := LastRunFuncForStore(store)("digest"); !errors.Is(err, want) {
		t.Fatalf("LastRunFuncForStore error = %v, want %v", err, want)
	}
	if _, err := LastRunAcrossStores(store)("digest"); !errors.Is(err, want) {
		t.Fatalf("LastRunAcrossStores error = %v, want %v", err, want)
	}
	if got := CursorFuncForStore(store)("digest"); got != 0 {
		t.Fatalf("CursorFuncForStore on error = %d, want 0", got)
	}
}

func TestScanRootsWithOptionsUsesExplicitRootsAndSkips(t *testing.T) {
	fs := fsys.NewFake()
	fs.Files["/low/digest.toml"] = []byte("[order]\nformula = \"low\"\ntrigger = \"manual\"\n")
	fs.Files["/high/digest.toml"] = []byte("[order]\nformula = \"high\"\ntrigger = \"manual\"\n")
	fs.Files["/high/keep.toml"] = []byte("[order]\nformula = \"keep\"\ntrigger = \"manual\"\n")
	orders, err := ScanRootsWithOptions(fs, []ScanRoot{{Dir: "/low"}, {Dir: "/high"}}, []string{"keep"}, ScanOptions{SuppressDeprecatedPathWarnings: true})
	if err != nil {
		t.Fatalf("ScanRootsWithOptions: %v", err)
	}
	if len(orders) != 1 || orders[0].Name != "digest" || orders[0].Formula != "high" {
		t.Fatalf("orders = %#v, want high-priority digest only", orders)
	}
}
