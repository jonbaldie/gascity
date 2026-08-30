package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func writeProjectIDMigrationFailBd(t *testing.T, binDir, captureDir string) {
	t.Helper()
	fakeBdScript := fmt.Sprintf(`#!/bin/sh
set -eu
capture_dir=%q
cmd="${1:-}"
case "$cmd" in
  init)
    : > "$capture_dir/init.called"
    exit 0
    ;;
  migrate)
    : > "$capture_dir/migrate.called"
    echo 'failed to compute repository ID: not a git repository' >&2
    exit 1
    ;;
  config|list)
    exit 0
    ;;
  *)
    exit 0
    ;;
esac
`, captureDir)
	if err := os.WriteFile(filepath.Join(binDir, "bd"), []byte(fakeBdScript), 0o755); err != nil {
		t.Fatal(err)
	}
}

func writeProjectIDHelperGC(t *testing.T, binDir, captureDir string) {
	t.Helper()
	fakeGCScript := fmt.Sprintf(`#!/bin/sh
set -eu
capture_dir=%q
cmd="$1 $2"
shift 2
case "$cmd" in
  'dolt-state ensure-project-id')
    metadata=''
    while [ "$#" -gt 0 ]; do
      case "$1" in
        --metadata)
          metadata="$2"
          shift 2
          ;;
        --host|--port|--user|--database)
          shift 2
          ;;
        *)
          exit 64
          ;;
      esac
    done
    : > "$capture_dir/helper.called"
    python3 - <<'PY' "$metadata"
import json, pathlib, sys
path = pathlib.Path(sys.argv[1])
data = json.loads(path.read_text())
data['project_id'] = 'helper-project-id'
path.write_text(json.dumps(data, indent=2) + '\n')
PY
    printf 'project_id\thelper-project-id\nmetadata_updated\ttrue\ndatabase_updated\ttrue\nsource\tgenerated\n'
    ;;
  'dolt-config normalize-scope')
    : > "$capture_dir/normalize.called"
    exit 0
    ;;
  *)
    echo "unexpected gc helper args: $cmd $*" >&2
    exit 64
    ;;
esac
`, captureDir)
	if err := os.WriteFile(filepath.Join(binDir, "gc-helper"), []byte(fakeGCScript), 0o755); err != nil {
		t.Fatal(err)
	}
}

func writeFastPathNormalizeBd(t *testing.T, binDir, captureDir string) {
	t.Helper()
	fakeBdScript := fmt.Sprintf(`#!/bin/sh
set -eu
capture_dir=%q
record_db() {
  python3 -c 'import json, pathlib, sys; meta = json.loads(pathlib.Path(sys.argv[1]).read_text()); log = pathlib.Path(sys.argv[2]); db = meta.get("dolt_database", ""); prefix = log.read_text() if log.exists() else ""; log.write_text(prefix + db + "\n")' "$1" "$2"
}
case "${1:-}" in
  config)
    record_db "$PWD/.beads/metadata.json" "$capture_dir/config-db.log"
    exit 0
    ;;
  migrate)
    record_db "$PWD/.beads/metadata.json" "$capture_dir/migrate-db.log"
    python3 -c 'import json, pathlib, sys; path = pathlib.Path(sys.argv[1]); meta = json.loads(path.read_text()); meta["project_id"] = "backfilled-project-id"; path.write_text(json.dumps(meta, indent=2) + "\n")' "$PWD/.beads/metadata.json"
    exit 0
    ;;
  list)
    exit 0
    ;;
  *)
    exit 0
    ;;
esac
`, captureDir)
	if err := os.WriteFile(filepath.Join(binDir, "bd"), []byte(fakeBdScript), 0o755); err != nil {
		t.Fatal(err)
	}
}

func writeFastPathNormalizeGC(t *testing.T, binDir string) {
	t.Helper()
	fakeGCScript := `#!/bin/sh
set -eu
subcmd="$1 $2"
shift 2
case "$subcmd" in
  "dolt-config normalize-scope")
    dir=""
    database=""
    while [ "$#" -gt 0 ]; do
      case "$1" in
        --city)
          shift 2
          ;;
        --dir)
          dir="$2"
          shift 2
          ;;
        --prefix)
          shift 2
          ;;
        --dolt-database)
          database="$2"
          shift 2
          ;;
        *)
          exit 66
          ;;
      esac
    done
    python3 -c 'import json, pathlib, sys; meta_path = pathlib.Path(sys.argv[1]); database = sys.argv[2]; meta = json.loads(meta_path.read_text()); meta["database"] = "dolt"; meta["backend"] = "dolt"; meta["dolt_mode"] = "server"; meta["dolt_database"] = database; [meta.pop(key, None) for key in ["dolt_host", "dolt_user", "dolt_password", "dolt_server_host", "dolt_server_port", "dolt_server_user", "dolt_port"]]; meta_path.write_text(json.dumps(meta, indent=2) + "\n")' "$dir/.beads/metadata.json" "$database"
    exit 0
    ;;
  "dolt-state ensure-project-id")
    exit 0
    ;;
  *)
    echo "unexpected gc helper args: $subcmd $*" >&2
    exit 64
    ;;
esac
`
	if err := os.WriteFile(filepath.Join(binDir, "gc-helper"), []byte(fakeGCScript), 0o755); err != nil {
		t.Fatal(err)
	}
}

func writeForcedFallbackInitBd(t *testing.T, binDir, initCountFile, initArgsFile, initStateFile string) {
	t.Helper()
	fakeBdScript := fmt.Sprintf(`#!/bin/sh
set -eu
case "${1:-}" in
  init)
    count=0
    if [ -f %q ]; then
      count=$(cat %q)
    fi
    count=$((count + 1))
    printf '%%s\n' "$count" > %q
    if [ -f "$BEADS_DIR/metadata.json" ]; then
      printf 'metadata=yes args=%%s\n' "$*" >> %q
    else
      printf 'metadata=no args=%%s\n' "$*" >> %q
    fi
    printf '%%s\n' "$*" >> %q
    exit 0
    ;;
  config|migrate|list)
    exit 0
    ;;
  *)
    exit 0
    ;;
esac
`, initCountFile, initCountFile, initCountFile, initStateFile, initStateFile, initArgsFile)
	if err := os.WriteFile(filepath.Join(binDir, "bd"), []byte(fakeBdScript), 0o755); err != nil {
		t.Fatal(err)
	}
}

func writeHqSchemaMissingUntilSecondInitDolt(t *testing.T, binDir, initCountFile string) {
	t.Helper()
	fakeDoltScript := fmt.Sprintf(`#!/bin/sh
set -eu
query=""
prev=""
for arg in "$@"; do
  if [ "$prev" = "-q" ]; then
    query="$arg"
    break
  fi
  prev="$arg"
done
case "$query" in
  'USE `+"`hq`"+`')
    exit 0
    ;;
  'CREATE DATABASE IF NOT EXISTS `+"`hq`"+`')
    exit 0
    ;;
  'DROP DATABASE IF EXISTS `+"`beads_gc`"+`')
    exit 0
    ;;
  'USE `+"`hq`"+`; SELECT 1 FROM config LIMIT 1')
    count=0
    if [ -f %q ]; then
      count=$(cat %q)
    fi
    if [ "$count" -lt 2 ]; then
      echo "table not found: config" >&2
      exit 1
    fi
    exit 0
    ;;
  'USE `+"`hq`"+`; INSERT INTO config (`+"`key`"+`, value) VALUES ('\''types.custom'\'', '\''molecule,convoy,message,event,gate,merge-request,agent,role,rig,session,spec,convergence'\'') ON DUPLICATE KEY UPDATE value = VALUES(value)')
    exit 0
    ;;
  'USE `+"`hq`"+`; INSERT INTO config (`+"`key`"+`, value) VALUES ('\''issue_prefix'\'', '\''gc'\'') ON DUPLICATE KEY UPDATE value = VALUES(value)')
    exit 0
    ;;
  *)
    exit 0
    ;;
esac
`, initCountFile, initCountFile)
	if err := os.WriteFile(filepath.Join(binDir, "dolt"), []byte(fakeDoltScript), 0o755); err != nil {
		t.Fatal(err)
	}
}

func writePortCaptureDoltSQLServer(t *testing.T, binDir, chosenPortFile string) {
	t.Helper()
	fakeScript := fmt.Sprintf(`#!/bin/sh
set -eu
chosen_file=%q
case "${1:-}" in
  config)
    exit 0
    ;;
  sql-server)
    config_file=""
    prev=""
    for arg in "$@"; do
      if [ "$prev" = "--config" ]; then
        config_file="$arg"
        break
      fi
      prev="$arg"
    done
    port=$(awk '/port:/ {print $2; exit}' "$config_file")
    printf '%%s\n' "$port" > "$chosen_file"
    exec python3 - "$port" <<'INNERPY'
import signal
import socket
import sys
import time
port = int(sys.argv[1])
sock = socket.socket()
sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
sock.bind(("0.0.0.0", port))
sock.listen(128)
sock.settimeout(1.0)
def _stop(*_args):
    raise SystemExit(0)
signal.signal(signal.SIGTERM, _stop)
signal.signal(signal.SIGINT, _stop)
while True:
    try:
        conn, _ = sock.accept()
        conn.close()
    except socket.timeout:
        continue
INNERPY
    ;;
  *)
    exit 0
    ;;
esac
`, chosenPortFile)
	if err := os.WriteFile(filepath.Join(binDir, "dolt"), []byte(fakeScript), 0o755); err != nil {
		t.Fatal(err)
	}
}

func writeCountingDoltSQLServer(t *testing.T, binDir, countFile string) {
	t.Helper()
	fakeScript := `#!/bin/sh
set -eu
count_file="` + countFile + `"
case "${1:-}" in
  config)
    exit 0
    ;;
  sql-server)
    count=0
    if [ -f "$count_file" ]; then
      count=$(cat "$count_file")
    fi
    count=$((count + 1))
    printf '%s\n' "$count" > "$count_file"
    config_file=""
    prev=""
    for arg in "$@"; do
      if [ "$prev" = "--config" ]; then
        config_file="$arg"
        break
      fi
      prev="$arg"
    done
    port=$(awk '/port:/ {print $2; exit}' "$config_file")
    data_dir=$(awk '/data_dir:/ {print $2; exit}' "$config_file" | tr -d '"')
    exec python3 - "$port" "$data_dir" <<'INNERPY'
import os
import signal
import socket
import sys
import time
port = int(sys.argv[1])
data_dir = sys.argv[2]
if data_dir:
    os.makedirs(data_dir, exist_ok=True)
    os.chdir(data_dir)
sock = socket.socket()
sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
sock.bind(("0.0.0.0", port))
sock.listen(128)
sock.settimeout(1.0)
def _stop(*_args):
    raise SystemExit(0)
signal.signal(signal.SIGTERM, _stop)
signal.signal(signal.SIGINT, _stop)
while True:
    try:
        conn, _ = sock.accept()
        conn.close()
    except socket.timeout:
        continue
INNERPY
    ;;
  *)
    exit 0
    ;;
esac
`
	if err := os.WriteFile(filepath.Join(binDir, "dolt"), []byte(fakeScript), 0o755); err != nil {
		t.Fatal(err)
	}
}

func writeDeletedInodeDoltSQLServer(t *testing.T, binDir, countFile, dataDir, markerFile string) {
	t.Helper()
	fakeScript := fmt.Sprintf(`#!/bin/sh
set -eu
count_file=%q
data_dir=%q
case "${1:-}" in
  config)
    exit 0
    ;;
  sql-server)
    count=0
    if [ -f "$count_file" ]; then
      count=$(cat "$count_file")
    fi
    count=$((count + 1))
    printf '%%s\n' "$count" > "$count_file"
    config_file=""
    prev=""
    for arg in "$@"; do
      if [ "$prev" = "--config" ]; then
        config_file="$arg"
        break
      fi
      prev="$arg"
    done
    port=$(awk '/port:/ {print $2; exit}' "$config_file")
    exec python3 - "$port" "$data_dir" %q <<'INNERPY'
import os
import signal
import socket
import sys
import time
port = int(sys.argv[1])
data_dir = sys.argv[2]
marker_path = sys.argv[3]
os.makedirs(data_dir, exist_ok=True)
os.chdir(data_dir)
open_file = None
if not os.path.exists(marker_path):
    with open(marker_path, "w") as marker:
        marker.write("held")
    stale = os.path.join(data_dir, "stale-open.txt")
    open_file = open(stale, "w+")
    open_file.write("stale")
    open_file.flush()
    os.unlink(stale)
sock = socket.socket()
sock.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
sock.bind(("0.0.0.0", port))
sock.listen(128)
sock.settimeout(1.0)
def _stop(*_args):
    raise SystemExit(0)
signal.signal(signal.SIGTERM, _stop)
signal.signal(signal.SIGINT, _stop)
while True:
    try:
        conn, _ = sock.accept()
        conn.close()
    except socket.timeout:
        continue
INNERPY
    ;;
  *)
    exit 0
    ;;
esac
`, countFile, dataDir, markerFile)
	if err := os.WriteFile(filepath.Join(binDir, "dolt"), []byte(fakeScript), 0o755); err != nil {
		t.Fatal(err)
	}
}

func runGcBeadsBdStart(t *testing.T, script string, env []string) {
	t.Helper()
	cmd := exec.Command(script, "start")
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("gc-beads-bd start failed: %v\n%s", err, out)
	}
}

func writeCountingInitBd(t *testing.T, binDir, initCountFile, initArgsFile string) {
	t.Helper()
	fakeBdScript := fmt.Sprintf(`#!/bin/sh
set -eu
case "${1:-}" in
  init)
    count=0
    if [ -f %q ]; then
      count=$(cat %q)
    fi
    count=$((count + 1))
    printf '%%s\n' "$count" > %q
    printf '%%s\n' "$*" >> %q
    exit 0
    ;;
  config|migrate|list)
    exit 0
    ;;
  *)
    exit 0
    ;;
esac
`, initCountFile, initCountFile, initCountFile, initArgsFile)
	if err := os.WriteFile(filepath.Join(binDir, "bd"), []byte(fakeBdScript), 0o755); err != nil {
		t.Fatal(err)
	}
}

func writeHqSchemaMissingUntilSecondInitDoltFailingInserts(t *testing.T, binDir, initCountFile string) {
	t.Helper()
	fakeDoltScript := fmt.Sprintf(`#!/bin/sh
set -eu
query=""
prev=""
for arg in "$@"; do
  if [ "$prev" = "-q" ]; then
    query="$arg"
    break
  fi
  prev="$arg"
done
case "$query" in
  'USE `+"`hq`"+`')
    exit 0
    ;;
  'CREATE DATABASE IF NOT EXISTS `+"`hq`"+`')
    exit 0
    ;;
  'DROP DATABASE IF EXISTS `+"`beads_gc`"+`')
    exit 0
    ;;
  'USE `+"`hq`"+`; SELECT 1 FROM config LIMIT 1')
    count=0
    if [ -f %q ]; then
      count=$(cat %q)
    fi
    if [ "$count" -lt 2 ]; then
      echo "table not found: config" >&2
      exit 1
    fi
    exit 0
    ;;
  'USE `+"`hq`"+`; INSERT INTO config (`+"`key`"+`, value) VALUES ('\''types.custom'\'', '\''molecule,convoy,message,event,gate,merge-request,agent,role,rig,session,spec,convergence'\'') ON DUPLICATE KEY UPDATE value = VALUES(value)')
    count=0
    if [ -f %q ]; then
      count=$(cat %q)
    fi
    if [ "$count" -lt 2 ]; then
      echo "table not found: config" >&2
      exit 1
    fi
    exit 0
    ;;
  'USE `+"`hq`"+`; INSERT INTO config (`+"`key`"+`, value) VALUES ('\''issue_prefix'\'', '\''gc'\'') ON DUPLICATE KEY UPDATE value = VALUES(value)')
    count=0
    if [ -f %q ]; then
      count=$(cat %q)
    fi
    if [ "$count" -lt 2 ]; then
      echo "table not found: config" >&2
      exit 1
    fi
    exit 0
    ;;
  *)
    exit 0
    ;;
esac
`, initCountFile, initCountFile, initCountFile, initCountFile, initCountFile, initCountFile)
	if err := os.WriteFile(filepath.Join(binDir, "dolt"), []byte(fakeDoltScript), 0o755); err != nil {
		t.Fatal(err)
	}
}

func writeNormalizeScopeInitBd(t *testing.T, binDir, probeLog string) {
	t.Helper()
	fakeBdScript := `#!/bin/sh
set -eu
case "${1:-}" in
  init)
    last=""
    for arg in "$@"; do
      last="$arg"
    done
    mkdir -p "$last/.beads"
    cat > "$last/.beads/metadata.json" <<'JSON'
{"database":"legacy","backend":"legacy","dolt_mode":"embedded","dolt_database":"wrong-db","dolt_server_host":"127.0.0.1","dolt_server_port":"3307"}
JSON
    cat > "$last/.beads/config.yaml" <<'YAML'
issue-prefix: stale
dolt.auto-start: true
dolt_server_port: 3307
YAML
    : > "$last/.beads/dolt-server.pid"
    : > "$last/.beads/dolt-server.lock"
    : > "$last/.beads/dolt-server.log"
    printf '3307\n' > "$last/.beads/dolt-server.port"
    exit 0
    ;;
  list)
    db=$(python3 -c 'import json, pathlib, sys; meta = json.loads(pathlib.Path(sys.argv[1]).read_text()); print(meta.get("dolt_database", ""), end="")' "$PWD/.beads/metadata.json")
    printf '%s\t%s\n' "${GC_FAKE_BD_CALLER:-unknown}" "$db" >> "` + probeLog + `"
    exit 0
    ;;
  migrate)
    python3 -c 'import json, pathlib, sys; path = pathlib.Path(sys.argv[1]); data = json.loads(path.read_text()); data["project_id"] = "normalized-project-id"; path.write_text(json.dumps(data, indent=2) + "\n")' "$PWD/.beads/metadata.json"
    exit 0
    ;;
  config|list)
    exit 0
    ;;
  *)
    exit 0
    ;;
esac
`
	if err := os.WriteFile(filepath.Join(binDir, "bd"), []byte(fakeBdScript), 0o755); err != nil {
		t.Fatal(err)
	}
}

func cleanupGcBeadsBdStop(t *testing.T, script string, env []string) {
	t.Helper()
	t.Cleanup(func() {
		stop := exec.Command(script, "stop")
		stop.Env = env
		_ = stop.Run()
	})
}
