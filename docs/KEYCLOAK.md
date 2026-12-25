# Keycloak & authentication guide

Authentication is **off by default**. One environment variable switches it on:

```dotenv
KEYCLOAK_ENABLED=true
```

| Mode | Behaviour |
|---|---|
| `false` | No login. Every request runs as `dev-admin` with all roles. Send `X-Dev-User: mary` / `X-Dev-Roles: approver` to simulate a specific user, which is handy for testing approvals and RBAC with curl. |
| `true` | The UI shows its own sign-in page (`UI_LOGIN=form`, default) or redirects to Keycloak (`UI_LOGIN=redirect`, Authorization Code + PKCE). The API requires `Authorization: Bearer <JWT>` and validates the signature (JWKS), expiry and issuer, plus the audience if one is set. Roles are enforced. |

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

For a user token, for example an approver deciding from their own app, use the `pms-portal` client. Tokens from `pms-ui` are reserved for the admin console (see below):

```bash
curl -s -X POST http://localhost:8180/realms/pms/protocol/openid-connect/token \
  -d grant_type=password -d client_id=pms-portal -d username=approver -d password=approver123
```

## Sign-in page (in the UI)

By default (`UI_LOGIN=form`) the console shows **its own sign-in page**. Users never see Keycloak, which stays the user and role store behind it.

```
browser ── POST /api/v1/auth/login {username,password} ──► backend ── password grant (pms-ui) ──► Keycloak
        ◄── access token (memory) + pms_session cookie ───        ◄── tokens ─────────────────────
```

* The backend refuses users without a `UI_ALLOWED_ROLES` role at sign-in (403, with a clear message).
* **Access token:** short-lived (Keycloak's access token lifespan), kept only in memory and refreshed automatically.
* **Refresh token:** kept in the `pms_session` cookie, which is `HttpOnly` (page scripts can't read it), `SameSite=Strict` (other sites can't make the browser send it), and scoped to `/api/v1/auth`. A page reload restores the session through `POST /api/v1/auth/refresh`. Set `AUTH_COOKIE_SECURE=true` behind HTTPS.
* **Sign out** calls `POST /api/v1/auth/logout`, which also ends the session in Keycloak.
* **Wrong passwords** are throttled per username + IP (5 in 5 minutes, then a 5-minute block, 429) and per IP (50). The log records username, IP and outcome, never the password.
* **Requirements:** the `pms-ui` client must allow *Direct access grants* (it does in `realm-export.json`). The UI and API must be served from the same origin (Vite and the nginx image proxy `/api`), so the cookie is sent.
* **Trade-off:** with an in-app form, Keycloak-side features such as MFA, social login or "update password on first login" are not available through the console. Users with a pending required action are refused with Keycloak's reason. If you need those, set `UI_LOGIN=redirect` to use Keycloak's own page.

## No login page?

`KEYCLOAK_ENABLED=true` tells the backend and UI to use Keycloak at `KEYCLOAK_URL`. With a local URL (`localhost` / `127.0.0.1`), `./scripts/dev.sh` handles Keycloak for you:
* it starts the Keycloak container (`docker compose --profile auth up -d keycloak`) and waits until the realm answers;
* it runs `scripts/keycloak-sync-personas.sh` once if the realm is missing the `pms-portal` client (an older volume);
* on Ctrl+C, it stops Keycloak again if this run started it (the data volume is kept). Use `KEEP_KEYCLOAK=true ./scripts/dev.sh` to leave it running.

For a remote Keycloak it only warns. To check by hand:

```bash
docker compose --profile auth up -d keycloak      # http://localhost:8180
curl -s localhost:8180/realms/pms/.well-known/openid-configuration | head -c 80   # should print JSON
```

When Keycloak is down, three places tell you:
* `dev.sh` prints a warning, if it could not start Keycloak.
* The server logs `keycloak is NOT reachable`.
* The sign-in page answers "the login server (Keycloak) is not reachable" (redirect mode: "Cannot reach the login server (Keycloak)").

After restarting Keycloak, reload the page.

## Admin-only console

The UI is for system administrators. Orders are created, fetched, filtered and retried by integrating systems through the API.

| Who | Keycloak client | Can use |
|---|---|---|
| System administrators | `pms-ui` (browser login) | the console and the whole API |
| Integrating systems | `pms-api` (client credentials) or one client per partner | the API, per role (`api_client`, `operator`, ...) |
| Users acting through another app | `pms-portal` (or that app's own client) | the API, per role (e.g. approvals) |

How it's enforced:
* **On the server.** A token whose `azp` is `KEYCLOAK_CLIENT_ID` (`pms-ui`) must hold one of `UI_ALLOWED_ROLES` (default `workflow_admin`). Otherwise every endpoint except `/me` answers 403. Hiding UI elements is not what protects anything.
* **In the UI.** It shows an "Access restricted" page with a sign-out button.
* **To let more people in:** for example, so approvers decide in the console, set `UI_ALLOWED_ROLES=workflow_admin,approver`.

Existing Keycloak volumes don't re-import the realm. `./scripts/keycloak-sync-personas.sh` also creates the `pms-portal` client.

Without Keycloak (`KEYCLOAK_ENABLED=false`) there is **no login at all**, and everyone is the dev admin. Use that only on your machine.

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
