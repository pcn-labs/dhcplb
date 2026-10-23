#!/usr/bin/env bash
# Runs the dhcplb override end-to-end test. Exits 0 only if every crafted
# packet was routed to the expected backend.
set -euo pipefail

cd "$(dirname "$0")"

compose() { docker compose "$@"; }

# Start from a clean slate so stale recordings from a previous run can't leak
# through the shared volume.
compose down -v --remove-orphans >/dev/null 2>&1 || true

set +e
compose up --build --abort-on-container-exit --exit-code-from runner
code=$?
# A runner stopped before it ran (another container exited first) reports 0, so
# the exit code alone is not a pass: require the runner's own verdict too.
if [ "$code" -eq 0 ] && ! compose logs runner 2>/dev/null | grep -Eq 'all [0-9]+ cases passed'; then
  echo "runner never reported a verdict; treating as a failure"
  code=1
fi
set -e

echo
echo "=== dhcplb logs ==="
compose logs dhcplb --no-log-prefix 2>/dev/null | tail -n 40 || true

compose down -v --remove-orphans >/dev/null 2>&1 || true

if [ "$code" -eq 0 ]; then
  echo "E2E PASSED"
else
  echo "E2E FAILED (exit $code)"
fi
exit "$code"
