#!/usr/bin/env bash
# Build a production bundle without Docker: one binary plus the UI files it serves.
#   ./scripts/build-prod.sh [out-dir]          (default: ./build)
#   cd build && UI_DIR=./ui ./pms-server       -> UI and API on :8080
set -euo pipefail
cd "$(dirname "$0")/.."
OUT=${1:-build}
mkdir -p "$OUT"
echo "==> UI (pms-ui/dist)"
(cd pms-ui && npm ci --no-audit --no-fund && VITE_API_URL= npm run build)
rm -rf "$OUT/ui" && cp -r pms-ui/dist "$OUT/ui"
echo "==> server"
(cd pms-back && GOWORK=off CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o "../$OUT/pms-server" ./cmd/server)
echo "done: $OUT/pms-server + $OUT/ui"
echo "run:  cd $OUT && UI_DIR=./ui APP_ENV=production ./pms-server   (set DATABASE_URL, KEYCLOAK_*, ... in the environment or .env)"
