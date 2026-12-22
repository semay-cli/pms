#!/usr/bin/env bash
# Fake users + end-to-end flows against a running stack (see docs/FIXTURES.md).
#
#   ./scripts/fixtures.sh personas            the fake users
#   ./scripts/fixtures.sh list                the scenarios
#   ./scripts/fixtures.sh seed                demo workflows + one order per scenario (once)
#   ./scripts/fixtures.sh run                 fresh orders for every scenario, asserted
#   ./scripts/fixtures.sh run -tag happy      only the fully successful paths
#   ./scripts/fixtures.sh run fo-auto-gold    one scenario by name
#
# Against the Docker stack the UI is on :3000:  ./scripts/fixtures.sh run -ui http://localhost:3000
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
envget() { grep -E "^$1=" "$ROOT/.env" 2>/dev/null | tail -n 1 | cut -d= -f2- || true; }
export MOCK_API_KEY="${MOCK_API_KEY:-$(envget MOCK_API_KEY)}"
cd "$ROOT/pms-back"
exec go run ./cmd/fixtures "$@"
