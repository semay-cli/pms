# Keycloak & authentication guide

Authentication is **off by default**. One environment variable switches it on:

```dotenv
KEYCLOAK_ENABLED=true
```

| Mode | Behaviour |
|---|---|
| `false` | No login. Every request runs as `dev-admin` with all roles. Send `X-Dev-User: mary` / `X-Dev-Roles: approver` to simulate a specific user, which is handy for testing approvals and RBAC with curl. |
| `true` | The UI redirects to Keycloak (Authorization Code + PKCE). The API requires `Authorization: Bearer <JWT>` and validates the signature (JWKS), expiry and issuer, plus the audience if one is set. Roles are enforced. |

The UI learns the mode at runtime from `GET /api/v1/config`, so you don't need to rebuild the frontend when you toggle it.

## 1. Start with Docker

```bash
cp .env.example .env
sed -i 's/^KEYCLOAK_ENABLED=.*/KEYCLOAK_ENABLED=true/' .env
docker compose --profile auth up --build
```

* Keycloak runs at http://localhost:8180 (admin console: `admin` / `admin`, set by `KEYCLOAK_ADMIN*`).
* The realm `pms` is imported from `keycloak/realm-export.json` on first start (`--import-realm`).
* The UI is at http://localhost:3000 (or http://localhost:5173 in dev).

## 2. Local backend with Keycloak in Docker

```bash
docker compose --profile auth up -d keycloak
# .env
KEYCLOAK_ENABLED=true
KEYCLOAK_URL=http://localhost:8180          # where the backend fetches JWKS
KEYCLOAK_PUBLIC_URL=http://localhost:8180   # must equal the token "iss" base
KEYCLOAK_REALM=pms
KEYCLOAK_CLIENT_ID=pms-ui
```

`KEYCLOAK_URL` and `KEYCLOAK_PUBLIC_URL` differ only when the backend reaches Keycloak by a different hostname than browsers do. In compose the backend uses `http://keycloak:8080` while the issuer is `http://localhost:8180`.

## 3. What the realm contains

**Roles** (realm roles):

| Role | Permissions |
|---|---|
| `workflow_admin` | Everything: design and publish workflows, connections, variables, DLQ, plus all other roles' rights |
| `operator` | Initiate, view, retry, cancel, skip and resume orders |
| `approver` | View orders and decide approval tasks whose `approver_roles` they hold |
| `api_client` | Machine access to initiate, view, retry and cancel |

**Clients**

| Client | Type | Use |
|---|---|---|
| `pms-ui` | public, PKCE S256 | Browser UI. Redirect URIs `http://localhost:5173/*` and `http://localhost:3000/*` |
| `pms-api` | confidential, service account (`api_client`) | External systems using client credentials. Demo secret `pms-api-secret` |

**Test users** (demo passwords, change them before any shared deployment):

| Username | Password | Roles |
|---|---|---|
| `admin` | `admin123` | workflow_admin, approver, operator |
| `approver` | `approver123` | approver |
| `operator` | `operator123` | operator |
| `wendy.admin` · `olivia.ops` · `mary.manager` · `frank.finance` · `pete.planner` | `<first name>123` | fixture personas, see [FIXTURES.md](FIXTURES.md). On an existing Keycloak volume run `./scripts/keycloak-sync-personas.sh` once |

## 4. Calling the API as an external system

```bash
TOKEN=$(curl -s -X POST http://localhost:8180/realms/pms/protocol/openid-connect/token \
  -d grant_type=client_credentials -d client_id=pms-api -d client_secret=pms-api-secret | jq -r .access_token)

curl -X POST http://localhost:8080/api/v1/orders/initiate \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"workflow_key":"order_fulfillment","payload":{...}}'
```

For testing a user token (the realm enables the direct grant on `pms-ui`):

```bash
curl -s -X POST http://localhost:8180/realms/pms/protocol/openid-connect/token \
  -d grant_type=password -d client_id=pms-ui -d username=approver -d password=approver123
```

## 5. Using your own Keycloak or IdP

1. Create the realm, or reuse one, and set `KEYCLOAK_REALM`.
2. Create the four roles. Realm roles and client roles are both read (`realm_access.roles` ∪ `resource_access.*.roles`), so client roles with the same names also work.
3. Create a public client for the UI with PKCE, a redirect URI of `<ui-origin>/*`, and a web origin of `<ui-origin>`. Set `KEYCLOAK_CLIENT_ID`.
4. Optionally set `KEYCLOAK_AUDIENCE` and add an audience mapper so tokens carry that `aud`.
5. Add the UI origin to `CORS_ORIGINS` if the UI is served from a different origin than the API.

Approval tasks match on role names. If an approval stage lists `approver_roles: ["finance_manager"]`, create that role in Keycloak and assign it. No code changes are needed.

## 6. Troubleshooting

| Symptom | Cause / fix |
|---|---|
| `401 invalid token: … issuer …` | `KEYCLOAK_PUBLIC_URL` doesn't match the token's `iss`. Decode the token and compare. The expected issuer is logged at startup (`keycloak auth enabled issuer=…`). |
| `401` after the realm was re-created | The signing keys changed. The JWKS cache (keyfunc) refreshes on an unknown key id, so if it persists, restart the backend. |
| Redirect loop or `invalid redirect_uri` | Add the UI origin to the `pms-ui` client's redirect URIs and web origins. |
| `403` on a decision | The user lacks every role listed in the task's `approver_roles`. |
| Login works but the UI shows no admin menus | The user lacks `workflow_admin`. Check the token's `realm_access.roles`. |
