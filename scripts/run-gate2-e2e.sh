#!/usr/bin/env bash
set -euo pipefail

# Runs real full-stack Gate 2 E2E tests:
#   Frontend Vue components + Pinia + generated Wails v3 bindings + @wailsio/runtime
#   -> HTTP /wails/runtime -> compiled Go `hesper -tags server` binary
#   -> real SQLite 3.54.1 + MySQL 8.4 + PostgreSQL 16 + MariaDB 11.4.
#
# Prerequisites for the 3 server engines (unless --sqlite-only is passed):
#   docker compose -f docker-compose.test.yml up -d --wait

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
SQLITE_ONLY=0
for arg in "$@"; do
  case "$arg" in
    --sqlite-only) SQLITE_ONLY=1 ;;
    *)
      echo "Unknown option: $arg" >&2
      echo "Usage: $0 [--sqlite-only]" >&2
      exit 2
      ;;
  esac
done

TMP_DIR="$(mktemp -d "${TMPDIR:-/tmp}/hesper-gate2-e2e.XXXXXX")"
SERVER_PID=""

cleanup() {
  if [[ -n "$SERVER_PID" ]] && kill -0 "$SERVER_PID" 2>/dev/null; then
    kill "$SERVER_PID" 2>/dev/null || true
    wait "$SERVER_PID" 2>/dev/null || true
  fi
  rm -rf "$TMP_DIR"
}
trap cleanup EXIT

PORT="${HESPER_E2E_PORT:-}"
if [[ -z "$PORT" ]]; then
  PORT="$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1]); s.close()')"
fi

SQLITE_DB="$TMP_DIR/gate2_e2e.sqlite"
python3 - "$SQLITE_DB" <<'PY'
import sqlite3, sys
conn = sqlite3.connect(sys.argv[1])
conn.executescript("""
CREATE TABLE users (
    id INTEGER PRIMARY KEY,
    name TEXT NOT NULL,
    score INTEGER NOT NULL,
    meta TEXT NULL
);
INSERT INTO users (id, name, score, meta) VALUES
    (1, 'alice', 10, '{"id":9007199254740993}'),
    (2, 'bob', 20, NULL);
""")
conn.commit()
conn.close()
PY

if [[ "${SKIP_FRONTEND_BUILD:-0}" != "1" ]] || [[ ! -f "$ROOT_DIR/frontend/dist/index.html" ]]; then
  echo "==> Building frontend assets for embedded Wails server..."
  pnpm --dir "$ROOT_DIR/frontend" build
fi

echo "==> Building headless hesper server binary (-tags server)..."
(cd "$ROOT_DIR" && CGO_ENABLED=0 go build -tags server -o "$TMP_DIR/hesper-server" .)

echo "==> Starting hesper-server on 127.0.0.1:${PORT} (isolated HESPER_DATA_DIR, file-only secret vault)..."
HESPER_DATA_DIR="$TMP_DIR/data" \
HESPER_SECRET_BACKEND="file" \
HESPER_PORT="$PORT" \
  "$TMP_DIR/hesper-server" >"$TMP_DIR/hesper-server.log" 2>&1 &
SERVER_PID=$!

READY=0
for _ in $(seq 1 80); do
  if ! kill -0 "$SERVER_PID" 2>/dev/null; then
    echo "hesper-server exited prematurely:" >&2
    cat "$TMP_DIR/hesper-server.log" >&2 || true
    exit 1
  fi
  if curl -fsS "http://127.0.0.1:${PORT}/" >/dev/null 2>&1; then
    READY=1
    break
  fi
  sleep 0.25
done

if [[ "$READY" != "1" ]]; then
  echo "Timed out waiting for hesper-server on 127.0.0.1:${PORT}" >&2
  cat "$TMP_DIR/hesper-server.log" >&2 || true
  exit 1
fi

export HESPER_E2E_URL="http://127.0.0.1:${PORT}"
export HESPER_E2E_SQLITE="$SQLITE_DB"

if [[ "$SQLITE_ONLY" == "1" ]]; then
  export HESPER_E2E_MYSQL=0
  export HESPER_E2E_POSTGRES=0
  export HESPER_E2E_MARIADB=0
  echo "==> Running Gate 2 real full-stack E2E (SQLite only)..."
  pnpm --dir "$ROOT_DIR/frontend" exec vitest run src/__tests__/grid-wails-sqlite-e2e.spec.ts
else
  export HESPER_E2E_MYSQL="${HESPER_E2E_MYSQL:-1}"
  export HESPER_E2E_POSTGRES="${HESPER_E2E_POSTGRES:-1}"
  export HESPER_E2E_MARIADB="${HESPER_E2E_MARIADB:-1}"
  echo "==> Running Gate 2 real full-stack E2E (SQLite + MySQL 8.4 + PostgreSQL 16 + MariaDB 11.4)..."
  pnpm --dir "$ROOT_DIR/frontend" exec vitest run \
    src/__tests__/grid-wails-sqlite-e2e.spec.ts \
    src/__tests__/grid-wails-real-db-e2e.spec.ts
fi
