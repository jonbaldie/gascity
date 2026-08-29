package main

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/gastownhall/gascity/internal/config"
)

func TestPrintProvenancePrintsNamedFieldGroups(t *testing.T) {
	var output bytes.Buffer
	printProvenance(&config.Provenance{
		Sources:   []string{"city.toml"},
		Agents:    map[string]string{"worker": "agents/worker/agent.toml"},
		Rigs:      map[string]string{"web": "rigs/web/rig.toml"},
		Workspace: map[string]string{"name": "city.toml"},
	}, &output)

	for _, want := range []string{"Sources (1 files):", "Agents:", "worker", "Rigs:", "web", "Workspace:", "name"} {
		if !strings.Contains(output.String(), want) {
			t.Fatalf("printProvenance() output = %q, want %q", output.String(), want)
		}
	}
}

func TestDoConfigShowMissingRemoteImportSuggestsInstall(t *testing.T) {
	clearGCEnv(t)
	dir := t.TempDir()
	t.Chdir(dir)
	if err := os.MkdirAll(".gc", 0o755); err != nil {
		t.Fatalf("MkdirAll(.gc): %v", err)
	}
	writeCityToml(t, dir, "[workspace]\nname = \"demo\"\n")
	writePackToml(t, dir, `[pack]
name = "demo"
schema = 1

[imports.tools]
source = "https://example.com/tools.git"
version = "^1.4"
`)

	var stdout, stderr bytes.Buffer
	code := doConfigShow(false, false, &stdout, &stderr)
	if code == 0 {
		t.Fatal("expected failure for missing remote import")
	}
	if got := stderr.String(); !bytes.Contains([]byte(got), []byte(`run "gc import install"`)) {
		t.Fatalf("stderr = %q, want install remediation", got)
	}
}
