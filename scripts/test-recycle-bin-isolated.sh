#!/usr/bin/env bash
# Requires explicitly supplied local PostgreSQL binaries. Creates a disposable,
# loopback-only database cluster; never reads an existing DSN or contacts K8s.
set -euo pipefail
ROOT=$(cd "$(dirname "$0")/.." && pwd)
cd "$ROOT"
: "${PG_BIN:?set PG_BIN to a local directory containing initdb and pg_ctl}"
test -x "$PG_BIN/initdb"; test -x "$PG_BIN/pg_ctl"
mkdir -p "$ROOT/.scratch"
DATA=$(mktemp -d "$ROOT/.scratch/recycle-isolated.XXXXXX")
cleanup() {
 "$PG_BIN/pg_ctl" -D "$DATA/db" -m fast stop >/dev/null 2>&1 || true
 rm -rf -- "$DATA"
}
trap cleanup EXIT INT TERM
"$PG_BIN/initdb" -D "$DATA/db" -U recycle_test --auth=trust --no-locale >"$DATA/init.log" 2>&1
PORT=$(python3 - <<'PY'
import socket
with socket.socket() as s:
    s.bind(("127.0.0.1", 0))
    print(s.getsockname()[1])
PY
)
"$PG_BIN/pg_ctl" -D "$DATA/db" -l "$DATA/server.log" -o "-h 127.0.0.1 -p $PORT -c unix_socket_directories=''" start
DSN="postgres://recycle_test@127.0.0.1:$PORT/postgres?sslmode=disable"
CONFIG_RECYCLE_TEST_DSN="$DSN" go test ./services/config/internal/data -run '^TestRecycleBinIsolatedPostgres$' -count=1 -v
CONFIG_RECYCLE_WATCH_DSN="$DSN" go test ./services/config/internal/service -run '^TestIndependentRecycleWatchStream(PG)?$' -count=1 -v
(cd web && pnpm build)
CONFIG_RECYCLE_BROWSER_DSN="$DSN" CONFIG_RECYCLE_BROWSER_EVIDENCE="${CONFIG_RECYCLE_BROWSER_EVIDENCE:-$ROOT/.scratch/recycle-bin-evidence}" go test ./services/config/internal/service -run '^TestRecycleBrowserIsolated$' -count=1 -v
