#!/usr/bin/env bash
set -uo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$repo_root"

# Preflight: required tools must exist before launching any child process.
for cmd in go npm; do
  if ! command -v "$cmd" >/dev/null 2>&1; then
    echo "error: required command '$cmd' is not installed or not on PATH." >&2
    exit 1
  fi
done

if [[ -f .env ]]; then
  set -a
  # shellcheck disable=SC1091
  source .env
  set +a
fi

if [[ -z "${DATABASE_URL:-}" ]]; then
  echo "error: DATABASE_URL is not set. Run 'cp .env.example .env' or export DATABASE_URL." >&2
  exit 1
fi

if [[ ! -d apps/web/node_modules ]]; then
  echo "error: frontend dependencies are not installed. Run 'make frontend-install' first." >&2
  exit 1
fi

stopping=0
status=0
api_pid=""
worker_pid=""
web_pid=""

cleanup() {
  if [[ "$stopping" -eq 1 ]]; then
    return 0
  fi
  stopping=1
  for pid in "$api_pid" "$worker_pid" "$web_pid"; do
    [[ -n "$pid" ]] || continue
    pkill -TERM -P "$pid" 2>/dev/null || true
    kill -TERM "$pid" 2>/dev/null || true
  done
  wait "$api_pid" "$worker_pid" "$web_pid" 2>/dev/null || true
}

handle_signal() {
  stopping=1
  cleanup
  exit 0
}
trap handle_signal INT TERM
trap cleanup EXIT

go run ./services/api &
api_pid=$!
go run ./services/worker &
worker_pid=$!
(cd apps/web && npm run dev) &
web_pid=$!

wait -n "$api_pid" "$worker_pid" "$web_pid" || status=$?

if [[ "$stopping" -eq 0 ]]; then
  if [[ "$status" -ne 0 ]]; then
    echo "error: a service exited unexpectedly with status $status." >&2
  fi
  stopping=1
  cleanup
  exit "$status"
fi
