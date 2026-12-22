#!/usr/bin/env bash
# Run the whole stack natively (no Docker for the app or database):
#   mock-rest :9001, mock-soap :9002, backend :8080, UI :5173
# Uses DATABASE_URL from ./.env (default: local Postgres database "pms"),
# so you can watch the schemas pms / mock_rest / mock_soap / mock_lookup live in psql or DataGrip.
#
#   ./scripts/dev.sh          start everything (Ctrl+C stops all) — no seeding
#   ./scripts/dev.sh --seed   same, then install demo workflows + demo orders once
#                             (safe to repeat: existing data is never duplicated)
#
# RabbitMQ: uses RABBITMQ_URL from .env; set BROKER=memory in .env to run without it.
# Keycloak (only if KEYCLOAK_ENABLED=true): docker compose --profile auth up -d keycloak
set -euo pipefail
SEED=false
for a in "$@"; do
  case "$a" in
    --seed) SEED=true ;;
    *) echo "unknown option $a (use --seed)"; exit 2 ;;
  esac
done
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"
[ -f .env ] || cp .env.example .env
# read KEY from .env without executing it (values may contain spaces)
envget() { local v; v="$(grep -E "^$1=" .env | tail -n 1 | cut -d= -f2-)"; v="${v%\"}"; v="${v#\"}"; printf '%s' "${!1:-$v}"; }
DATABASE_URL="$(envget DATABASE_URL)"
LOGS="$ROOT/.dev/logs"; mkdir -p "$LOGS" "$ROOT/.dev/bin"

echo "▶ building Go binaries"
(cd mock-services && go build -trimpath -ldflags="-s -w" -o "$ROOT/.dev/bin/mock-rest" ./cmd/mock-rest && go build -o "$ROOT/.dev/bin/mock-soap" ./cmd/mock-soap)
(cd pms-back && go build -trimpath -ldflags="-s -w" -o "$ROOT/.dev/bin/pms-server" ./cmd/server && go build -o "$ROOT/.dev/bin/fixtures" ./cmd/fixtures)
[ -d pms-ui/node_modules ] || (cd pms-ui && npm install)

pids=()
killtree() { local c; for c in $(pgrep -P "$1"); do killtree "$c"; done; kill "$1" 2>/dev/null || true; }
cleanup() { trap - EXIT INT TERM; echo; echo "■ stopping"; for p in "${pids[@]}"; do killtree "$p"; done; wait 2>/dev/null || true; }
trap cleanup EXIT INT TERM

export MOCK_DB_DSN="${MOCK_DB_DSN:-$DATABASE_URL}"
"$ROOT/.dev/bin/mock-rest" >"$LOGS/mock-rest.log" 2>&1 & pids+=($!)
"$ROOT/.dev/bin/mock-soap" >"$LOGS/mock-soap.log" 2>&1 & pids+=($!)
sleep 1
# LOG_OUTPUT=stdout,file in .env also writes rotated JSON logs to .dev/logs/pms-server.json.log
(cd pms-back && LOG_FILE="$LOGS/pms-server.json.log" "$ROOT/.dev/bin/pms-server") >"$LOGS/backend.log" 2>&1 & pids+=($!)
(cd pms-ui && npx vite --port 5173 --strictPort) >"$LOGS/ui.log" 2>&1 & pids+=($!)

for i in $(seq 1 30); do curl -sf localhost:8080/api/v1/health >/dev/null && break; sleep 1; done
if $SEED; then
  echo "▶ seeding demo data (log: $LOGS/seed.log)"
  MOCK_API_KEY="$(envget MOCK_API_KEY)" "$ROOT/.dev/bin/fixtures" seed >"$LOGS/seed.log" 2>&1 \
    && tail -n 1 "$LOGS/seed.log" || echo "  seeding had failures, see $LOGS/seed.log"
fi
cat <<MSG

  UI          http://localhost:5173
  Swagger     http://localhost:8080/api/docs
  Health      http://localhost:8080/api/v1/health
  Mock REST   http://localhost:9001/health      Mock SOAP  http://localhost:9002/soap/credit?wsdl
  Database    $DATABASE_URL   (schemas: pms, mock_rest, mock_soap, mock_lookup)
  Logs        $LOGS/*.log     (tail -f .dev/logs/backend.log)
  Test flows  ./scripts/fixtures.sh run      (fake users + end-to-end checks, see docs/FIXTURES.md)

  Ctrl+C to stop.
MSG
wait -n "${pids[@]}" || true
echo "a process exited, see $LOGS/*.log"; exit 1
