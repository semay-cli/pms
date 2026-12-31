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
# Keycloak: when KEYCLOAK_ENABLED=true and KEYCLOAK_URL is local, the Keycloak container is started
#   automatically (docker compose --profile auth up -d keycloak) and stopped again on exit if this
#   run started it. KEEP_KEYCLOAK=true ./scripts/dev.sh leaves it running.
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

# ---- Keycloak: started automatically when KEYCLOAK_ENABLED=true -------------
KC_ON="$(envget KEYCLOAK_ENABLED)"
KC_STARTED=false
if [ "$KC_ON" = "true" ]; then
  KC_URL="$(envget KEYCLOAK_URL)"; KC_URL="${KC_URL:-http://localhost:8180}"; KC_URL="${KC_URL%/}"
  KC_REALM="$(envget KEYCLOAK_REALM)"; KC_REALM="${KC_REALM:-pms}"
  kc_up() { curl -sf -m 3 "$KC_URL/realms/$KC_REALM/.well-known/openid-configuration" >/dev/null; }
  if kc_up; then
    echo "▶ keycloak already running at $KC_URL"
  elif [[ "$KC_URL" =~ ^https?://(localhost|127\.0\.0\.1)(:|/|$) ]] && command -v docker >/dev/null && docker compose version >/dev/null 2>&1; then
    echo "▶ starting keycloak (docker compose --profile auth up -d keycloak)"
    if docker compose --profile auth up -d keycloak >"$LOGS/keycloak-start.log" 2>&1; then
      KC_STARTED=true
      for i in $(seq 1 90); do kc_up && break; sleep 2; done
      if kc_up; then echo "  keycloak ready at $KC_URL"; else echo "⚠ keycloak did not become ready; see: docker compose logs keycloak"; fi
    else
      echo "⚠ could not start keycloak, see $LOGS/keycloak-start.log"
    fi
  else
    echo "⚠ KEYCLOAK_ENABLED=true but Keycloak is not reachable at $KC_URL (realm $KC_REALM)."
    echo "  It is not a local Docker Keycloak, so start it yourself, or set KEYCLOAK_ENABLED=false in .env."
  fi
  # an existing Keycloak volume never re-imports the realm file: add what is
  # missing (pms-portal client, fixture personas) once, without resetting it every run
  if $KC_STARTED || kc_up; then
    probe="$(curl -s -m 3 -X POST "$KC_URL/realms/$KC_REALM/protocol/openid-connect/token" -d grant_type=password -d client_id=pms-portal || true)"
    if [[ "$probe" == *invalid_client* ]] && docker compose --profile auth ps --status running keycloak 2>/dev/null | grep -q keycloak; then
      echo "▶ keycloak realm is missing the pms-portal client: running scripts/keycloak-sync-personas.sh"
      ./scripts/keycloak-sync-personas.sh >"$LOGS/keycloak-sync.log" 2>&1 && echo "  done" || echo "⚠ sync failed, see $LOGS/keycloak-sync.log"
    fi
  fi
fi

pids=()
killtree() { local c; for c in $(pgrep -P "$1"); do killtree "$c"; done; kill "$1" 2>/dev/null || true; }
cleanup() {
  trap - EXIT INT TERM; echo; echo "■ stopping"
  for p in "${pids[@]}"; do killtree "$p"; done; wait 2>/dev/null || true
  # stop Keycloak only if this run started it (its data volume is kept)
  if $KC_STARTED && [ "${KEEP_KEYCLOAK:-false}" != "true" ]; then
    echo "■ stopping keycloak (KEEP_KEYCLOAK=true keeps it running)"; docker compose --profile auth stop keycloak >/dev/null 2>&1 || true
  fi
}
trap cleanup EXIT INT TERM

export MOCK_DB_DSN="${MOCK_DB_DSN:-$DATABASE_URL}"
"$ROOT/.dev/bin/mock-rest" >"$LOGS/mock-rest.log" 2>&1 & pids+=($!)
"$ROOT/.dev/bin/mock-soap" >"$LOGS/mock-soap.log" 2>&1 & pids+=($!)
sleep 1
# LOG_OUTPUT=stdout,file in .env also writes rotated JSON logs to .dev/logs/pms-server.json.log
(cd pms-back && LOG_FILE="$LOGS/pms-server.json.log" "$ROOT/.dev/bin/pms-server") >"$LOGS/backend.log" 2>&1 & pids+=($!)
(cd pms-ui && npx vite --port 5173 --strictPort) >"$LOGS/ui.log" 2>&1 & pids+=($!)

for i in $(seq 1 30); do curl -sf localhost:9595/api/v1/health >/dev/null && break; sleep 1; done
if $SEED; then
  echo "▶ seeding demo data (log: $LOGS/seed.log)"
  MOCK_API_KEY="$(envget MOCK_API_KEY)" "$ROOT/.dev/bin/fixtures" seed >"$LOGS/seed.log" 2>&1 \
    && tail -n 1 "$LOGS/seed.log" || echo "  seeding had failures, see $LOGS/seed.log"
fi
cat <<MSG

  UI          http://localhost:5173
  Swagger     http://localhost:9595/api/docs
  Health      http://localhost:9595/api/v1/health
  Mock REST   http://localhost:9001/health      Mock SOAP  http://localhost:9002/soap/credit?wsdl
  Database    $DATABASE_URL   (schemas: pms, mock_rest, mock_soap, mock_lookup)
  Logs        $LOGS/*.log     (tail -f .dev/logs/backend.log)
  Test flows  ./scripts/fixtures.sh run      (fake users + end-to-end checks, see docs/FIXTURES.md)

  Ctrl+C to stop.
MSG
wait -n "${pids[@]}" || true
echo "a process exited, see $LOGS/*.log"; exit 1
