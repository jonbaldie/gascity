package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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

func fakeManagedConfigWriterGCHeader(invocationFile string) string {
	return fmt.Sprintf(`#!/bin/sh
set -eu
invocation_file=%q
subcmd="$1 $2"
shift 2
case "$subcmd" in
`, invocationFile)
}

func fakeManagedGCWriteManagedCase() string {
	return `  "dolt-config write-managed")
    config_file=""
    host=""
    port=""
    data_dir=""
    log_level="warning"
    while [ "$#" -gt 0 ]; do
      case "$1" in
        --file)
          config_file="$2"
          shift 2
          ;;
        --host)
          host="$2"
          shift 2
          ;;
        --port)
          port="$2"
          shift 2
          ;;
        --data-dir)
          data_dir="$2"
          shift 2
          ;;
        --log-level)
          log_level="$2"
          shift 2
          ;;
        *)
          echo "unexpected arg: $1" >&2
          exit 65
          ;;
      esac
    done
    printf 'gc dolt-config write-managed\n' >> "$invocation_file"
    mkdir -p "$(dirname "$config_file")"
    cat > "$config_file" <<EOF
# rendered by fake gc
log_level: $log_level
listener:
  port: $port
  host: $host
  max_connections: 1000
  read_timeout_millis: 300000
  write_timeout_millis: 300000

data_dir: "$data_dir"

behavior:
  auto_gc_behavior:
    enable: true
    archive_level: 1
EOF
    ;;
`
}

func fakeManagedGCAllocatePortCase() string {
	return `  "dolt-state allocate-port")
    while [ "$#" -gt 0 ]; do
      case "$1" in
        --city|--state-file)
          shift 2
          ;;
        *)
          echo "unexpected arg: $1" >&2
          exit 66
          ;;
      esac
    done
    printf 'gc dolt-state allocate-port\n' >> "$invocation_file"
    printf '3311\n'
    ;;
`
}

func fakeManagedGCInspectManagedCase() string {
	return `  "dolt-state inspect-managed")
    while [ "$#" -gt 0 ]; do
      case "$1" in
        --city|--port)
          shift 2
          ;;
        *)
          echo "unexpected arg: $1" >&2
          exit 66
          ;;
      esac
    done
    printf 'gc dolt-state inspect-managed\n' >> "$invocation_file"
    printf 'managed_pid\t0\n'
    printf 'managed_source\t\n'
    printf 'managed_owned\tfalse\n'
    printf 'managed_deleted_inodes\tfalse\n'
    printf 'port_holder_pid\t0\n'
    printf 'port_holder_owned\tfalse\n'
    printf 'port_holder_deleted_inodes\tfalse\n'
    ;;
`
}

func fakeManagedGCExistingManagedCase() string {
	return `  "dolt-state existing-managed")
    while [ "$#" -gt 0 ]; do
      case "$1" in
        --city|--host|--port|--user|--timeout-ms)
          shift 2
          ;;
        *)
          echo "unexpected arg: $1" >&2
          exit 66
          ;;
      esac
    done
    printf 'gc dolt-state existing-managed\n' >> "$invocation_file"
    printf 'managed_pid\t0\n'
    printf 'managed_owned\tfalse\n'
    printf 'deleted_inodes\tfalse\n'
    printf 'state_port\t0\n'
    printf 'ready\tfalse\n'
    printf 'reusable\tfalse\n'
    ;;
`
}

func fakeManagedGCProbeManagedCase() string {
	return `  "dolt-state probe-managed")
    while [ "$#" -gt 0 ]; do
      case "$1" in
        --city|--host|--port)
          shift 2
          ;;
        *)
          echo "unexpected arg: $1" >&2
          exit 66
          ;;
      esac
    done
    printf 'gc dolt-state probe-managed\n' >> "$invocation_file"
    printf 'running\tfalse\n'
    printf 'port_holder_pid\t0\n'
    printf 'port_holder_owned\tfalse\n'
    printf 'port_holder_deleted_inodes\tfalse\n'
    printf 'tcp_reachable\tfalse\n'
    ;;
`
}

func fakeManagedGCWaitReadyCase() string {
	return `  "dolt-state wait-ready")
    while [ "$#" -gt 0 ]; do
      case "$1" in
        --city|--host|--port|--user|--pid|--timeout-ms)
          shift 2
          ;;
        --check-deleted)
          shift 1
          ;;
        *)
          echo "unexpected arg: $1" >&2
          exit 66
          ;;
      esac
    done
    printf 'gc dolt-state wait-ready\n' >> "$invocation_file"
    printf 'ready\ttrue\n'
    printf 'pid_alive\ttrue\n'
    printf 'deleted_inodes\tfalse\n'
    ;;
`
}

func fakeManagedGCStopManagedCase() string {
	return `  "dolt-state stop-managed")
    while [ "$#" -gt 0 ]; do
      case "$1" in
        --city|--port)
          shift 2
          ;;
        *)
          echo "unexpected arg: $1" >&2
          exit 66
          ;;
      esac
    done
    printf 'gc dolt-state stop-managed\n' >> "$invocation_file"
    printf 'had_pid\ttrue\n'
    printf 'pid\t123\n'
    printf 'forced\tfalse\n'
    ;;
`
}

func fakeManagedGCRecoverManagedCase() string {
	return `  "dolt-state recover-managed")
    while [ "$#" -gt 0 ]; do
      case "$1" in
        --city|--host|--port|--user|--log-level|--timeout-ms)
          shift 2
          ;;
        *)
          echo "unexpected arg: $1" >&2
          exit 66
          ;;
      esac
    done
    printf 'gc dolt-state recover-managed\n' >> "$invocation_file"
    printf 'diagnosed_read_only\t%s\n' "${GC_FAKE_RECOVER_DIAGNOSED_READ_ONLY:-false}"
    printf 'had_pid\ttrue\n'
    printf 'forced\tfalse\n'
    printf 'ready\ttrue\n'
    printf 'pid\t12345\n'
    printf 'port\t3311\n'
    printf 'healthy\ttrue\n'
    ;;
`
}

func fakeManagedGCQueryProbeCase() string {
	return `  "dolt-state query-probe")
    while [ "$#" -gt 0 ]; do
      case "$1" in
        --host|--port|--user)
          shift 2
          ;;
        *)
          echo "unexpected arg: $1" >&2
          exit 66
          ;;
      esac
    done
    printf 'gc dolt-state query-probe\n' >> "$invocation_file"
    ;;
`
}

func fakeManagedGCReadOnlyCheckCase() string {
	return `  "dolt-state read-only-check")
    while [ "$#" -gt 0 ]; do
      case "$1" in
        --host|--port|--user)
          shift 2
          ;;
        *)
          echo "unexpected arg: $1" >&2
          exit 66
          ;;
      esac
    done
    printf 'gc dolt-state read-only-check\n' >> "$invocation_file"
    exit 1
    ;;
`
}

func fakeManagedGCPreflightCleanCase() string {
	return `  "dolt-state preflight-clean")
    while [ "$#" -gt 0 ]; do
      case "$1" in
        --city)
          shift 2
          ;;
        *)
          echo "unexpected arg: $1" >&2
          exit 66
          ;;
      esac
    done
    printf 'gc dolt-state preflight-clean\n' >> "$invocation_file"
    ;;
`
}

func fakeManagedGCRuntimeLayoutCase() string {
	return `  "dolt-state runtime-layout")
    city=""
    while [ "$#" -gt 0 ]; do
      case "$1" in
        --city)
          city="$2"
          shift 2
          ;;
        *)
          echo "unexpected arg: $1" >&2
          exit 66
          ;;
      esac
    done
    pack_dir="$city/.gc/runtime/packs/dolt-from-gc"
    printf 'gc dolt-state runtime-layout\n' >> "$invocation_file"
    printf 'GC_PACK_STATE_DIR\t%s\n' "$pack_dir"
    printf 'GC_DOLT_DATA_DIR\t%s\n' "$city/.beads/dolt"
    printf 'GC_DOLT_LOG_FILE\t%s\n' "$pack_dir/dolt.log"
    printf 'GC_DOLT_STATE_FILE\t%s\n' "$pack_dir/dolt-provider-state.json"
    printf 'GC_DOLT_PID_FILE\t%s\n' "$pack_dir/dolt.pid"
    printf 'GC_DOLT_LOCK_FILE\t%s\n' "$pack_dir/dolt.lock"
    printf 'GC_DOLT_CONFIG_FILE\t%s\n' "$pack_dir/dolt-config.yaml"
    ;;
`
}

func fakeManagedGCStartManagedCase() string {
	return `  "dolt-state start-managed")
    city=""
    host=""
    port=""
    log_level="warning"
    while [ "$#" -gt 0 ]; do
      case "$1" in
        --city)
          city="$2"
          shift 2
          ;;
        --host|--port|--user|--log-level|--timeout-ms)
          if [ "$1" = "--host" ]; then host="$2"; fi
          if [ "$1" = "--port" ]; then port="$2"; fi
          if [ "$1" = "--log-level" ]; then log_level="$2"; fi
          shift 2
          ;;
        *)
          echo "unexpected arg: $1" >&2
          exit 66
          ;;
      esac
    done
    pack_dir="$city/.gc/runtime/packs/dolt-from-gc"
    data_dir="$city/.beads/dolt"
    config_file="$pack_dir/dolt-config.yaml"
    state_file="$pack_dir/dolt-provider-state.json"
    pid_file="$pack_dir/dolt.pid"
    printf 'gc dolt-state start-managed\n' >> "$invocation_file"
    if [ -n "${GC_FAKE_FD9_STATUS_FILE:-}" ]; then
      if (: >&9) 2>/dev/null; then
        printf 'open\n' > "$GC_FAKE_FD9_STATUS_FILE"
      else
        printf 'closed\n' > "$GC_FAKE_FD9_STATUS_FILE"
      fi
    fi
    mkdir -p "$pack_dir" "$data_dir"
    cat > "$config_file" <<EOF
# rendered by fake gc
log_level: $log_level
listener:
  port: $port
  host: $host
  max_connections: 1000
  read_timeout_millis: 300000
  write_timeout_millis: 300000

data_dir: "$data_dir"

behavior:
  auto_gc_behavior:
    enable: true
    archive_level: 1
EOF
    printf '12345\n' > "$pid_file"
    printf '{"running":true,"pid":12345,"port":%s,"data_dir":"%s","started_at":"2026-04-14T00:00:00Z"}\n' "$port" "$data_dir" > "$state_file"
    printf 'ready\ttrue\n'
    printf 'pid\t12345\n'
    printf 'port\t%s\n' "$port"
    printf 'address_in_use\tfalse\n'
    printf 'attempts\t1\n'
    ;;
`
}

func fakeManagedGCWriteProviderCase() string {
	return `  "dolt-state write-provider")
    state_file=""
    pid=""
    running=""
    port=""
    data_dir=""
    while [ "$#" -gt 0 ]; do
      case "$1" in
        --file)
          state_file="$2"
          shift 2
          ;;
        --pid)
          pid="$2"
          shift 2
          ;;
        --running)
          running="$2"
          shift 2
          ;;
        --port)
          port="$2"
          shift 2
          ;;
        --data-dir)
          data_dir="$2"
          shift 2
          ;;
        --started-at)
          shift 2
          ;;
        *)
          echo "unexpected arg: $1" >&2
          exit 67
          ;;
      esac
    done
    printf 'gc dolt-state write-provider\n' >> "$invocation_file"
    mkdir -p "$(dirname "$state_file")"
    printf '{"running":%s,"pid":%s,"port":%s,"data_dir":"%s","started_at":"2026-04-14T00:00:00Z"}\n' "$running" "$pid" "$port" "$data_dir" > "$state_file"
    ;;
`
}

func fakeManagedGCCleanupCases() string {
	return `  dolt-state\ *cleanup*|dolt-state\ *preflight*|dolt-state\ *quarantine*|dolt-state\ *stale*)
    printf 'gc %s\n' "$subcmd" >> "$invocation_file"
    ;;
  *)
    echo "unexpected gc args: $subcmd $*" >&2
    exit 64
    ;;
esac
`
}

func fakeManagedConfigWriterGCScript(invocationFile string) string {
	return fakeManagedConfigWriterGCHeader(invocationFile) +
		fakeManagedGCWriteManagedCase() +
		fakeManagedGCAllocatePortCase() +
		fakeManagedGCInspectManagedCase() +
		fakeManagedGCExistingManagedCase() +
		fakeManagedGCProbeManagedCase() +
		fakeManagedGCWaitReadyCase() +
		fakeManagedGCStopManagedCase() +
		fakeManagedGCRecoverManagedCase() +
		fakeManagedGCQueryProbeCase() +
		fakeManagedGCReadOnlyCheckCase() +
		fakeManagedGCPreflightCleanCase() +
		fakeManagedGCRuntimeLayoutCase() +
		fakeManagedGCStartManagedCase() +
		fakeManagedGCWriteProviderCase() +
		fakeManagedGCCleanupCases()
}

func concurrentStarterWaitGCHeader(invocationFile, startedFile, nowFile string) string {
	return fmt.Sprintf(`#!/bin/sh
set -eu
invocation_file=%q
started_file=%q
now_file=%q
subcmd="$1 $2"
shift 2
case "$subcmd" in
`, invocationFile, startedFile, nowFile)
}

func concurrentStarterWaitGCNowMSCase() string {
	return `  "dolt-state now-ms")
    if [ -f "$now_file" ]; then
      now=$(cat "$now_file")
    else
      now=1000000
    fi
    printf '%s\n' "$now"
    printf '%s\n' $((now + 250)) > "$now_file"
    ;;
`
}

func concurrentStarterWaitGCRuntimeLayoutCase(layout managedDoltRuntimeLayout) string {
	return fmt.Sprintf(`  "dolt-state runtime-layout")
    city=""
    while [ "$#" -gt 0 ]; do
      case "$1" in
        --city)
          city="$2"
          shift 2
          ;;
        *)
          exit 66
          ;;
      esac
    done
    printf 'gc dolt-state runtime-layout\n' >> "$invocation_file"
    printf 'GC_PACK_STATE_DIR\t%%s\n' %q
    printf 'GC_DOLT_DATA_DIR\t%%s\n' %q
    printf 'GC_DOLT_LOG_FILE\t%%s\n' %q
    printf 'GC_DOLT_STATE_FILE\t%%s\n' %q
    printf 'GC_DOLT_PID_FILE\t%%s\n' %q
    printf 'GC_DOLT_LOCK_FILE\t%%s\n' %q
    printf 'GC_DOLT_CONFIG_FILE\t%%s\n' %q
    ;;
`, layout.PackStateDir, layout.DataDir, layout.LogFile, layout.StateFile, layout.PIDFile, layout.LockFile, layout.ConfigFile)
}

func concurrentStarterWaitGCExistingManagedCase() string {
	return `  "dolt-state existing-managed")
    while [ "$#" -gt 0 ]; do
      case "$1" in
        --city|--host|--port|--user|--timeout-ms)
          shift 2
          ;;
        *)
          exit 66
          ;;
      esac
    done
    printf 'gc dolt-state existing-managed\n' >> "$invocation_file"
    if [ -f "$started_file" ]; then
      printf 'managed_pid\t4242\n'
      printf 'managed_owned\ttrue\n'
      printf 'deleted_inodes\tfalse\n'
      printf 'state_port\t3311\n'
      printf 'ready\ttrue\n'
      printf 'reusable\ttrue\n'
    else
      printf 'managed_pid\t0\n'
      printf 'managed_owned\tfalse\n'
      printf 'deleted_inodes\tfalse\n'
      printf 'state_port\t0\n'
      printf 'ready\tfalse\n'
      printf 'reusable\tfalse\n'
    fi
    ;;
`
}

func concurrentStarterWaitGCProbeManagedCase() string {
	return `  "dolt-state probe-managed")
    while [ "$#" -gt 0 ]; do
      case "$1" in
        --city|--host|--port)
          shift 2
          ;;
        *)
          exit 66
          ;;
      esac
    done
    printf 'gc dolt-state probe-managed
' >> "$invocation_file"
    printf 'running	true
'
    printf 'port_holder_pid	4242
'
    printf 'port_holder_owned	true
'
    printf 'port_holder_deleted_inodes	false
'
    printf 'tcp_reachable	true
'
    ;;
`
}

func concurrentStarterWaitGCQueryProbeCase() string {
	return `  "dolt-state query-probe")
    while [ "$#" -gt 0 ]; do
      case "$1" in
        --host|--port|--user)
          shift 2
          ;;
        *)
          exit 66
          ;;
      esac
    done
    printf 'gc dolt-state query-probe
' >> "$invocation_file"
    if [ -f "$started_file" ]; then
      exit 0
    fi
    exit 1
    ;;
`
}

func concurrentStarterWaitGCWriteProviderCase() string {
	return `  "dolt-state write-provider")
    state_file=""
    pid=""
    running=""
    port=""
    data_dir=""
    while [ "$#" -gt 0 ]; do
      case "$1" in
        --file)
          state_file="$2"
          shift 2
          ;;
        --pid)
          pid="$2"
          shift 2
          ;;
        --running)
          running="$2"
          shift 2
          ;;
        --port)
          port="$2"
          shift 2
          ;;
        --data-dir)
          data_dir="$2"
          shift 2
          ;;
        --started-at)
          shift 2
          ;;
        *)
          exit 66
          ;;
      esac
    done
    printf 'gc dolt-state write-provider
' >> "$invocation_file"
    mkdir -p "$(dirname "$state_file")"
    printf '{"running":%s,"pid":%s,"port":%s,"data_dir":"%s","started_at":"2026-04-14T00:00:00Z"}
' "$running" "$pid" "$port" "$data_dir" > "$state_file"
    ;;
  *)
    echo "unexpected gc args: $subcmd $*" >&2
    exit 64
    ;;
esac
`
}

func concurrentStarterWaitGCScript(invocationFile, startedFile, nowFile string, layout managedDoltRuntimeLayout) string {
	return concurrentStarterWaitGCHeader(invocationFile, startedFile, nowFile) +
		concurrentStarterWaitGCNowMSCase() +
		concurrentStarterWaitGCRuntimeLayoutCase(layout) +
		concurrentStarterWaitGCExistingManagedCase() +
		concurrentStarterWaitGCProbeManagedCase() +
		concurrentStarterWaitGCQueryProbeCase() +
		concurrentStarterWaitGCWriteProviderCase()
}

func remainingBudgetWaitGCHeader(invocationFile, nowFile string) string {
	return fmt.Sprintf(`#!/bin/sh
set -eu
invocation_file=%q
now_file=%q
subcmd="$1 $2"
shift 2
case "$subcmd" in
`, invocationFile, nowFile)
}

func remainingBudgetWaitGCNowMSCase() string {
	return `  "dolt-state now-ms")
    if [ -f "$now_file" ]; then
      step=$(cat "$now_file")
    else
      step=0
    fi
    case "$step" in
      0)
        printf '1000000\n'
        printf '1\n' > "$now_file"
        ;;
      1)
        printf '1000000\n'
        printf '2\n' > "$now_file"
        ;;
      *)
        printf '1001000\n'
        printf '3\n' > "$now_file"
        ;;
    esac
    ;;
`
}

func remainingBudgetWaitGCExistingManagedCase() string {
	return `  "dolt-state existing-managed")
    timeout_ms=""
    while [ "$#" -gt 0 ]; do
      case "$1" in
        --city|--host|--port|--user)
          shift 2
          ;;
        --timeout-ms)
          timeout_ms="$2"
          shift 2
          ;;
        *)
          exit 66
          ;;
      esac
    done
    printf 'gc dolt-state existing-managed timeout=%s\n' "$timeout_ms" >> "$invocation_file"
    if [ "${timeout_ms:-0}" -gt 1500 ]; then
      sleep 2
    fi
    printf 'managed_pid\t4242\n'
    printf 'managed_owned\ttrue\n'
    printf 'deleted_inodes\tfalse\n'
    printf 'state_port\t3311\n'
    printf 'ready\tfalse\n'
    printf 'reusable\tfalse\n'
    ;;
`
}

func remainingBudgetWaitGCProbeManagedCase() string {
	return `  "dolt-state probe-managed")
    while [ "$#" -gt 0 ]; do
      case "$1" in
        --city|--host|--port)
          shift 2
          ;;
        *)
          exit 66
          ;;
      esac
    done
    printf 'gc dolt-state probe-managed\n' >> "$invocation_file"
    printf 'running\tfalse\n'
    printf 'port_holder_pid\t0\n'
    printf 'port_holder_owned\tfalse\n'
    printf 'port_holder_deleted_inodes\tfalse\n'
    printf 'tcp_reachable\tfalse\n'
    ;;
  *)
    echo "unexpected gc args: $subcmd $*" >&2
    exit 64
    ;;
esac
`
}

func remainingBudgetWaitGCScript(invocationFile, nowFile string, layout managedDoltRuntimeLayout) string {
	return remainingBudgetWaitGCHeader(invocationFile, nowFile) +
		remainingBudgetWaitGCNowMSCase() +
		concurrentStarterWaitGCRuntimeLayoutCase(layout) +
		remainingBudgetWaitGCExistingManagedCase() +
		remainingBudgetWaitGCProbeManagedCase()
}

func liveLockInodeFakeDoltScript() string {
	return `#!/bin/sh
set -eu
case "${1:-}" in
  config)
    exit 0
    ;;
  sql-server)
    printf 'sql-server\n' >> "$GC_FAKE_DOLT_INVOCATION_FILE"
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
}

func setupEnsureReadyTransientProbeCity(t *testing.T) (cityPath, script, binDir, countFile, port string) {
	t.Helper()
	cityPath = t.TempDir()
	if err := os.MkdirAll(filepath.Join(cityPath, ".gc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := MaterializeBuiltinPacks(cityPath); err != nil {
		t.Fatalf("MaterializeBuiltinPacks: %v", err)
	}
	script = gcBeadsBdScriptPath(cityPath)
	binDir = filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	countFile = filepath.Join(t.TempDir(), "dolt-start-count")
	writeCountingDoltSQLServer(t, binDir, countFile)
	port = freeLoopbackPort(t)
	return cityPath, script, binDir, countFile, port
}

func armEnsureReadyPoisonEnv(t *testing.T, cityPath, binDir, port string) (poisonStateFile string, baseEnv []string) {
	t.Helper()
	poisonRuntimeDir := filepath.Join(t.TempDir(), "poison-runtime")
	poisonPackStateDir := filepath.Join(poisonRuntimeDir, "packs", "dolt")
	poisonStateFile = filepath.Join(poisonPackStateDir, "dolt-provider-state.json")
	t.Setenv("GC_CITY_RUNTIME_DIR", poisonRuntimeDir)
	t.Setenv("GC_PACK_STATE_DIR", poisonPackStateDir)
	t.Setenv("GC_DOLT_STATE_FILE", poisonStateFile)
	baseEnv = sanitizedBaseEnv(
		"GC_CITY_PATH="+cityPath,
		"GC_BIN=",
		"GC_DOLT_PORT="+port,
		"PATH="+strings.Join([]string{binDir, os.Getenv("PATH")}, string(os.PathListSeparator)),
	)
	return poisonStateFile, baseEnv
}

func writeOnceFailNCShim(t *testing.T) string {
	t.Helper()
	realNC, err := exec.LookPath("nc")
	if err != nil {
		t.Skip("nc not installed")
	}
	shimDir := filepath.Join(t.TempDir(), "shim")
	if err := os.MkdirAll(shimDir, 0o755); err != nil {
		t.Fatal(err)
	}
	probeFile := filepath.Join(shimDir, "nc-once")
	shimPath := filepath.Join(shimDir, "nc")
	shim := fmt.Sprintf(`#!/bin/sh
set -eu
probe_file=%q
real_nc=%q
if [ ! -f "$probe_file" ]; then
  : > "$probe_file"
  exit 1
fi
exec "$real_nc" "$@"
`, probeFile, realNC)
	if err := os.WriteFile(shimPath, []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	return shimDir
}

func runGcBeadsBdScript(t *testing.T, script string, env []string, args ...string) {
	t.Helper()
	cmd := exec.Command(script, args...)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("gc-beads-bd %s failed: %v\n%s", strings.Join(args, " "), err, out)
	}
}

func readGcBeadsDoltPID(t *testing.T, cityPath string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(cityPath, ".gc", "runtime", "packs", "dolt", "dolt.pid"))
	if err != nil {
		t.Fatalf("read pid file: %v", err)
	}
	pid := strings.TrimSpace(string(data))
	if pid == "" {
		t.Fatal("pid file is empty")
	}
	return pid
}
