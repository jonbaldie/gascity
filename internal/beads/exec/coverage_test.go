package exec

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/beads"
)

func TestExecWireHelpersPreserveFieldsAndMetadata(t *testing.T) {
	priority := 1
	created := time.Date(2026, 8, 30, 12, 0, 0, 0, time.UTC)
	input := beads.Bead{
		ID: "id", Title: "title", Status: "open", Type: "task", Priority: &priority,
		CreatedAt: created, Assignee: "agent", From: "sender", ParentID: "parent", Ref: "ref",
		Needs: []string{"dep"}, Description: "description", Labels: []string{"label"},
		Metadata: map[string]string{"text": "value", "number": "42", "flag": "true"},
	}
	data, err := json.Marshal(map[string]any{
		"id": input.ID, "title": input.Title, "status": input.Status, "type": input.Type,
		"priority": priority, "created_at": input.CreatedAt, "assignee": input.Assignee,
		"from": input.From, "parent_id": input.ParentID, "ref": input.Ref, "needs": input.Needs,
		"description": input.Description, "labels": input.Labels,
		"metadata": map[string]any{"text": "value", "number": 42, "flag": true},
	})
	if err != nil {
		t.Fatal(err)
	}
	got, err := parseBead(string(data))
	if err != nil {
		t.Fatalf("parseBead: %v", err)
	}
	if got.ID != input.ID || got.Title != input.Title || got.Status != input.Status || got.Type != input.Type || got.Assignee != input.Assignee || got.From != input.From || got.ParentID != input.ParentID || got.Ref != input.Ref || got.Description != input.Description || !reflect.DeepEqual(got.Needs, input.Needs) || !reflect.DeepEqual(got.Labels, input.Labels) || !got.CreatedAt.Equal(created) {
		t.Fatalf("parsed bead fields = %#v", got)
	}
	if got.Priority == nil || *got.Priority != priority || got.Metadata["text"] != "value" || got.Metadata["number"] != "42" || got.Metadata["flag"] != "true" {
		t.Fatalf("parsed bead optional fields = %#v", got)
	}
	if empty, err := parseBeadList(""); err != nil || empty == nil || len(empty) != 0 {
		t.Fatalf("empty bead list = %#v, %v", empty, err)
	}
	if _, err := parseBead("not-json"); err == nil || !strings.Contains(err.Error(), "parsing JSON") {
		t.Fatalf("invalid bead error = %v", err)
	}
	if _, err := parseBeadList("not-json"); err == nil || !strings.Contains(err.Error(), "parsing JSON") {
		t.Fatalf("invalid bead list error = %v", err)
	}
	if coerceMetadata(nil) != nil || coerceMetadata(map[string]json.RawMessage{}) != nil {
		t.Fatal("empty metadata should be nil")
	}
}

func TestExecMarshalHelpersPreserveOptionalFields(t *testing.T) {
	priority := 2
	title, status, description, parent, assignee := "title", "closed", "desc", "parent", "agent"
	create, err := marshalCreate(beads.Bead{
		Title: title, Type: "bug", Priority: &priority, Labels: []string{"label"}, ParentID: parent,
		Ref: "ref", Needs: []string{"dep"}, Description: description, Assignee: assignee, From: "from",
		Metadata: map[string]string{"key": "value"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var createGot createRequest
	if err := json.Unmarshal(create, &createGot); err != nil {
		t.Fatal(err)
	}
	if createGot.Title != title || createGot.Type != "bug" || createGot.Priority == nil || *createGot.Priority != priority || !reflect.DeepEqual(createGot.Labels, []string{"label"}) || createGot.ParentID != parent || createGot.Ref != "ref" || !reflect.DeepEqual(createGot.Needs, []string{"dep"}) || createGot.Description != description || createGot.Assignee != assignee || createGot.From != "from" || createGot.Metadata["key"] != "value" {
		t.Fatalf("create wire = %#v", createGot)
	}
	update, err := marshalUpdate(beads.UpdateOpts{
		Title: &title, Status: &status, Priority: &priority, Description: &description, ParentID: &parent,
		Assignee: &assignee, Labels: []string{"add"}, RemoveLabels: []string{"remove"}, Metadata: map[string]string{"key": "value"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var updateGot updateRequest
	if err := json.Unmarshal(update, &updateGot); err != nil {
		t.Fatal(err)
	}
	if updateGot.Title == nil || *updateGot.Title != title || updateGot.Status == nil || *updateGot.Status != status || updateGot.Priority == nil || *updateGot.Priority != priority || updateGot.Description == nil || *updateGot.Description != description || updateGot.ParentID == nil || *updateGot.ParentID != parent || updateGot.Assignee == nil || *updateGot.Assignee != assignee || !reflect.DeepEqual(updateGot.Labels, []string{"add"}) || !reflect.DeepEqual(updateGot.RemoveLabels, []string{"remove"}) || updateGot.Metadata["key"] != "value" {
		t.Fatalf("update wire = %#v", updateGot)
	}
}

func TestExecListCommandSelectionAndFilters(t *testing.T) {
	if got := listCommand(beads.ListQuery{ParentID: "parent", Label: "label"}); !reflect.DeepEqual(got, []string{"children", "parent"}) {
		t.Fatalf("parent command = %#v", got)
	}
	if got := listCommand(beads.ListQuery{Label: "label", Limit: 5}); !reflect.DeepEqual(got, []string{"list-by-label", "label", "0"}) {
		t.Fatalf("label command = %#v", got)
	}
	query := beads.ListQuery{Status: "open", Assignee: "agent", Type: "task", Limit: 3}
	if got := filteredListCommand(query); !reflect.DeepEqual(got, []string{"list", "--status=open", "--assignee=agent", "--type=task", "--limit=3"}) {
		t.Fatalf("filtered command = %#v", got)
	}
	query.CreatedBefore = time.Now()
	if got := filteredListCommand(query); !reflect.DeepEqual(got, []string{"list", "--status=open", "--assignee=agent", "--type=task"}) {
		t.Fatalf("created-before command = %#v", got)
	}
	if got := filteredListCommand(beads.ListQuery{Limit: 0}); !reflect.DeepEqual(got, []string{"list"}) {
		t.Fatalf("zero-limit command = %#v", got)
	}
}

func TestExecEnvironmentFilteringAndNotFoundDetection(t *testing.T) {
	for _, key := range []string{"GC_BEADS_PREFIX", "GC_CITY", "GC_CITY_PATH", "GC_CITY_ROOT", "GC_CITY_RUNTIME_DIR", "GC_PROVIDER", "GC_RIG", "GC_RIG_ROOT", "GC_STORE_ROOT", "GC_STORE_SCOPE", "BEADS_CONFIG", "GC_DOLT_HOST"} {
		if !stripExecEnvKey(key) {
			t.Errorf("stripExecEnvKey(%q) = false", key)
		}
	}
	if stripExecEnvKey("PATH") {
		t.Fatal("ordinary environment key was stripped")
	}
	env := execProcessEnv(map[string]string{"Z_OVERRIDE": "z", "A_OVERRIDE": "a"})
	for _, entry := range env {
		if strings.HasPrefix(entry, "GC_CITY=") || strings.HasPrefix(entry, "BEADS_CONFIG=") {
			t.Fatalf("filtered environment contains %q", entry)
		}
	}
	if !isNotFoundError(fmt.Errorf("no issue found for id")) || !isNotFoundError(fmt.Errorf("BEAD NOT FOUND")) || isNotFoundError(fmt.Errorf("permission denied")) {
		t.Fatal("not-found detection mismatch")
	}
}
