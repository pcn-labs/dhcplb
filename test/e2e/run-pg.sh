#!/usr/bin/env bash
# Runs the PostgreSQL-backed dhcplb end-to-end test. Exits 0 only if every
# crafted packet was routed to the expected backend, both from the seeded
# database state and after the database is changed underneath a running relay.
set -euo pipefail

cd "$(dirname "$0")"

compose() { docker compose -f docker-compose.pg.yml "$@"; }

# Start from a clean slate so stale recordings and an already-initialised
# database volume cannot leak through.
compose down -v --remove-orphans >/dev/null 2>&1 || true

set +e
compose up --build --abort-on-container-exit --exit-code-from pgrunner
code=$?
set -e

echo
echo "=== dhcplb logs ==="
compose logs dhcplb --no-log-prefix 2>/dev/null | tail -n 60 || true

compose down -v --remove-orphans >/dev/null 2>&1 || true

if [ "$code" -eq 0 ]; then
  echo "PG E2E PASSED"
else
  echo "PG E2E FAILED (exit $code)"
fi
exit "$code"
