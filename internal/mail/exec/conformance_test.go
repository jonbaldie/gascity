package exec //nolint:revive // internal package, always imported with alias

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/gastownhall/gascity/internal/mail"
	"github.com/gastownhall/gascity/internal/mail/mailtest"
)

// statefulScript returns a shell script body that maintains message state
// in a temp directory. Each message is stored as a file with line-based
// format: id\nfrom\nto\nsubject\nbody\ntimestamp\nstatus\nthread_id\nreply_to
func TestExecConformance(t *testing.T) {
	mailtest.RunProviderTests(t, func(t *testing.T) mail.Provider {
		dir := t.TempDir()
		stateDir := filepath.Join(dir, "state")
		if err := os.MkdirAll(filepath.Join(stateDir, "messages"), 0o755); err != nil {
			t.Fatal(err)
		}

		scriptPath := filepath.Join(dir, "mail-provider")
		if err := os.WriteFile(scriptPath, []byte(statefulScript(stateDir)), 0o755); err != nil {
			t.Fatal(err)
		}

		return NewProvider(scriptPath)
	})
}
