#!/usr/bin/env bash
# DESTRUCTIVE: drops the PMS schemas (pms, mock_rest, mock_soap, mock_lookup) from
# the database in DATABASE_URL so the next start re-migrates and re-seeds a clean demo.
# Other schemas in the same database are not touched. Stop the stack first.
set -euo pipefail
cd "$(dirname "$0")/.."
# read KEY from .env without executing it (values may contain spaces)
envget() { local v; v="$(grep -E "^$1=" .env | tail -n 1 | cut -d= -f2-)"; v="${v%\"}"; v="${v#\"}"; printf '%s' "${!1:-$v}"; }
DATABASE_URL="$(envget DATABASE_URL)"
read -r -p "Drop schemas pms, mock_rest, mock_soap, mock_lookup in: $DATABASE_URL ? [y/N] " ok
[ "$ok" = "y" ] || { echo aborted; exit 1; }
psql "$DATABASE_URL" -v ON_ERROR_STOP=1 -c 'DROP SCHEMA IF EXISTS pms, mock_rest, mock_soap, mock_lookup CASCADE'
echo "done: run ./scripts/dev.sh to re-create and re-seed"
