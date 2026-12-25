#!/usr/bin/env bash
# Creates (or resets the password and roles of) every fixture persona in the
# running Keycloak container's "pms" realm.
#
# Keycloak only imports keycloak/realm-export.json into an EMPTY data volume,
# so an existing installation never picks up users added later. Run this
# instead of wiping the volume:
#
#   docker compose --profile auth up -d keycloak
#   ./scripts/keycloak-sync-personas.sh
set -euo pipefail
cd "$(dirname "$0")/.."

envget() { grep -E "^$1=" .env 2>/dev/null | tail -1 | cut -d= -f2- || true; }
ADMIN_USER="$(envget KEYCLOAK_ADMIN)";        ADMIN_USER="${ADMIN_USER:-admin}"
ADMIN_PASS="$(envget KEYCLOAK_ADMIN_PASSWORD)"; ADMIN_PASS="${ADMIN_PASS:-admin}"
REALM="$(envget KEYCLOAK_REALM)";             REALM="${REALM:-pms}"

kc() { docker compose --profile auth exec -T keycloak /opt/keycloak/bin/kcadm.sh "$@" </dev/null; }

kc config credentials --server http://localhost:8080 --realm master \
  --user "$ADMIN_USER" --password "$ADMIN_PASS" >/dev/null

# integration client for user tokens (fixtures, partner apps); pms-ui admits admins only
if kc get clients -r "$REALM" -q clientId=pms-portal --fields id | grep -q '"id"'; then
  echo "client pms-portal exists"
else
  kc create clients -r "$REALM" -s clientId=pms-portal -s 'name=Integration portal (user tokens)' -s enabled=true \
    -s publicClient=true -s standardFlowEnabled=false -s directAccessGrantsEnabled=true >/dev/null
  echo "create client pms-portal"
fi

# username<TAB>password<TAB>first<TAB>last<TAB>role,role
python3 - <<'EOF' |
import json
for p in json.load(open("pms-back/cmd/fixtures/data/personas.json"))["personas"]:
    if not p.get("password"):
        continue  # machine clients use client_credentials
    first, _, last = p["name"].partition(" ")
    print("\t".join([p["username"], p["password"], first, last or "-", ",".join(p["roles"])]))
EOF
while IFS=$'\t' read -r user pass first last roles; do
  if kc get users -r "$REALM" -q exact=true -q "username=$user" --fields id | grep -q '"id"'; then
    echo "update $user"
  else
    kc create users -r "$REALM" -s "username=$user" -s enabled=true -s emailVerified=true \
      -s "email=$user@pms.local" -s "firstName=$first" -s "lastName=$last" >/dev/null
    echo "create $user"
  fi
  kc set-password -r "$REALM" --username "$user" --new-password "$pass" >/dev/null
  args=()
  IFS=',' read -ra rs <<<"$roles"
  for r in "${rs[@]}"; do args+=(--rolename "$r"); done
  kc add-roles -r "$REALM" --uusername "$user" "${args[@]}" >/dev/null
done
echo "done — see: (cd pms-back && go run ./cmd/fixtures personas)"
