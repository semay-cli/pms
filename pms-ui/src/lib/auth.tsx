// Auth-aware shell. Reads GET /api/v1/config:
//
// * keycloak_enabled=false: no sign-in; the backend injects a dev admin.
// * login_mode=form (default): the app shows its own sign-in page. The
//   backend checks the credentials with Keycloak (POST /api/v1/auth/login),
//   returns a short-lived access token (kept in memory only) and stores the
//   refresh token in an HttpOnly cookie, so a reload restores the session via
//   POST /api/v1/auth/refresh. The browser never talks to Keycloak.
// * login_mode=redirect: OIDC Authorization Code + PKCE against Keycloak's
//   own login page (oidc-client-ts).
import { createContext, useContext, useEffect, useMemo, useRef, useState, type FormEvent, type ReactNode } from 'react'
import { UserManager, WebStorageStateStore, type User } from 'oidc-client-ts'
import { Eye, EyeOff, Loader2, LockKeyhole, Workflow } from 'lucide-react'
import { api, setTokenProvider, type PublicConfig } from './api'
import type { Principal } from './types'

interface AuthState {
  config: PublicConfig | null
  principal: Principal | null
  authEnabled: boolean
  hasRole: (...roles: string[]) => boolean
  logout: () => void
}

const Ctx = createContext<AuthState>({
  config: null, principal: null, authEnabled: false, hasRole: () => false, logout: () => {},
})

export const useAuth = () => useContext(Ctx)

// ------------------------------------------------------------ form session

interface SessionResponse { access_token: string; expires_in: number; principal: Principal }

class AuthCallError extends Error {
  status: number
  constructor(status: number, message: string) { super(message); this.status = status }
}

async function authCall(path: 'login' | 'refresh' | 'logout', body?: unknown): Promise<SessionResponse | null> {
  const res = await fetch(`/api/v1/auth/${path}`, {
    method: 'POST',
    credentials: 'same-origin',
    headers: { 'Content-Type': 'application/json', Accept: 'application/json' },
    body: JSON.stringify(body ?? {}),
  })
  if (res.status === 204) return null
  const data = await res.json().catch(() => ({}))
  if (!res.ok) throw new AuthCallError(res.status, data?.error || res.statusText)
  return data as SessionResponse
}

/** Keeps the access token in memory and refreshes it shortly before expiry. */
function createFormSession(onExpired: (wasSignedIn: boolean) => void) {
  let token: string | null = null
  let signedIn = false
  let expiresAt = 0
  let inflight: Promise<string | null> | null = null

  const accept = (r: SessionResponse) => {
    token = r.access_token
    signedIn = true
    expiresAt = Date.now() + Math.max(10, r.expires_in - 20) * 1000 // refresh 20s early
    return r
  }
  const refresh = () => {
    inflight ??= authCall('refresh')
      .then((r) => (r ? accept(r).access_token : null))
      .catch((e) => {
        token = null
        if (e instanceof AuthCallError && (e.status === 401 || e.status === 403)) {
          const was = signedIn
          signedIn = false
          onExpired(was)
        }
        return null
      })
      .finally(() => { inflight = null })
    return inflight
  }
  return {
    accept,
    refresh,
    clear: () => { token = null; expiresAt = 0; signedIn = false },
    provider: async () => (token && Date.now() < expiresAt ? token : refresh()),
  }
}

// ---------------------------------------------------------------- provider

export function AuthProvider({ children }: { children: ReactNode }) {
  const [config, setConfig] = useState<PublicConfig | null>(null)
  const [principal, setPrincipal] = useState<Principal | null>(null)
  const [mgr, setMgr] = useState<UserManager | null>(null)
  const [error, setError] = useState<{ msg: string; keycloak?: string } | null>(null)
  const [needLogin, setNeedLogin] = useState(false)
  const [notice, setNotice] = useState<string | null>(null)
  const session = useRef<ReturnType<typeof createFormSession> | null>(null)

  useEffect(() => {
    let cancelled = false
    ;(async () => {
      try {
        const cfg = await api.config()
        if (cancelled) return
        setConfig(cfg)
        if (!cfg.keycloak_enabled) {
          setTokenProvider(null)
        } else if ((cfg.login_mode ?? 'form') === 'form') {
          const s = createFormSession((wasSignedIn) => {
            setPrincipal(null)
            setNotice(wasSignedIn ? 'Your session has ended. Please sign in again.' : null)
            setNeedLogin(true)
          })
          session.current = s
          setTokenProvider(s.provider)
          const token = await s.refresh() // existing session cookie?
          if (cancelled) return
          if (!token) {
            setNeedLogin(true)
            return
          }
        } else {
          const kcUrl = `${cfg.keycloak.url.replace(/\/$/, '')}/realms/${cfg.keycloak.realm}`
          const m = new UserManager({
            authority: kcUrl,
            client_id: cfg.keycloak.client_id,
            redirect_uri: `${window.location.origin}/auth/callback`,
            post_logout_redirect_uri: window.location.origin,
            response_type: 'code',
            scope: 'openid profile email',
            automaticSilentRenew: true,
            userStore: new WebStorageStateStore({ store: window.localStorage }),
          })
          setMgr(m)
          try {
            const r = await fetch(`${kcUrl}/.well-known/openid-configuration`)
            if (!r.ok) throw new Error(`HTTP ${r.status}: realm "${cfg.keycloak.realm}" not found`)
          } catch (e: any) {
            if (!cancelled) setError({ msg: e?.message ?? String(e), keycloak: kcUrl })
            return
          }
          let user: User | null = null
          if (window.location.pathname === '/auth/callback') {
            user = await m.signinRedirectCallback()
            window.history.replaceState({}, '', (user.state as string) || '/')
          } else {
            user = await m.getUser()
          }
          if (!user || user.expired) {
            await m.signinRedirect({ state: window.location.pathname + window.location.search })
            return
          }
          setTokenProvider(async () => {
            const u = await m.getUser()
            if (u && !u.expired) return u.access_token
            try {
              const r = await m.signinSilent()
              return r?.access_token ?? null
            } catch {
              await m.signinRedirect({ state: window.location.pathname })
              return null
            }
          })
        }
        const me = await api.me()
        if (!cancelled) setPrincipal(me.principal)
      } catch (e: any) {
        if (!cancelled) setError({ msg: e?.message ?? String(e) })
      }
    })()
    return () => {
      cancelled = true
    }
  }, [])

  const value = useMemo<AuthState>(() => ({
    config,
    principal,
    authEnabled: !!config?.keycloak_enabled,
    hasRole: (...roles: string[]) => {
      const have = principal?.roles ?? []
      if (have.includes('workflow_admin')) return true
      return roles.some((r) => have.includes(r))
    },
    logout: () => {
      if (mgr) {
        void mgr.signoutRedirect()
        return
      }
      if (session.current) {
        session.current.clear()
        void authCall('logout').catch(() => {}).finally(() => window.location.assign('/'))
      }
    },
  }), [config, principal, mgr])

  if (error) {
    return (
      <div className="flex h-full items-center justify-center p-8">
        <div className="max-w-md rounded-xl border border-rose-200 bg-white p-6 shadow-sm">
          {error.keycloak ? (
            <>
              <h1 className="text-lg font-semibold text-rose-700">Cannot reach the login server (Keycloak)</h1>
              <p className="mt-2 text-sm text-slate-600">Sign-in is enabled (<code>KEYCLOAK_ENABLED=true</code>) but <code>{error.keycloak}</code> does not answer: {error.msg}</p>
              <p className="mt-3 text-xs text-slate-500">Start it with <code>docker compose --profile auth up -d keycloak</code>, or set <code>KEYCLOAK_ENABLED=false</code> in .env for local development without login.</p>
            </>
          ) : (
            <>
              <h1 className="text-lg font-semibold text-rose-700">Cannot reach the workflow engine</h1>
              <p className="mt-2 text-sm text-slate-600">{error.msg}</p>
              <p className="mt-3 text-xs text-slate-500">Is the backend running on :8080? (cd pms-back &amp;&amp; go run ./cmd/server)</p>
            </>
          )}
          <button className="mt-4 rounded-md bg-slate-900 px-3 py-1.5 text-sm text-white" onClick={() => window.location.reload()}>Retry</button>
        </div>
      </div>
    )
  }
  if (needLogin && session.current) {
    return (
      <LoginPage
        notice={notice}
        allowedRoles={config?.ui_allowed_roles}
        onLogin={async (username, password) => {
          const r = await authCall('login', { username, password })
          if (!r) throw new Error('unexpected response')
          session.current!.accept(r)
          setPrincipal(r.principal)
          setNotice(null)
          setNeedLogin(false)
        }}
      />
    )
  }
  if (!principal) {
    return <div className="flex h-full items-center justify-center text-sm text-slate-500">Loading workspace…</div>
  }
  // Redirect mode only: a signed-in user without a console role. (The form
  // login refuses such users before they get a session; the backend enforces
  // the same rule for every token issued to the UI client.)
  const allowed = config?.ui_allowed_roles?.length ? config.ui_allowed_roles : ['workflow_admin']
  if (config?.keycloak_enabled && !allowed.some((r) => principal.roles.includes(r)) && !principal.roles.includes('workflow_admin')) {
    return (
      <div className="flex h-full items-center justify-center p-8">
        <div className="max-w-md rounded-xl border border-slate-200 bg-white p-6 shadow-sm">
          <h1 className="text-lg font-semibold text-slate-900">Access restricted</h1>
          <p className="mt-2 text-sm text-slate-600">
            You are signed in as <span className="font-medium">{principal.name || principal.username}</span>, but this console is only
            for system administrators ({allowed.join(', ')}).
          </p>
          <p className="mt-2 text-sm text-slate-600">
            Orders are created, tracked and retried by integrating systems through the API. Ask an administrator if you need access.
          </p>
          <button className="mt-4 rounded-md bg-slate-900 px-3 py-1.5 text-sm text-white" onClick={() => value.logout()}>Sign out</button>
        </div>
      </div>
    )
  }
  return <Ctx.Provider value={value}>{children}</Ctx.Provider>
}

// -------------------------------------------------------------- login page

function LoginPage({ onLogin, notice, allowedRoles }: { onLogin: (u: string, p: string) => Promise<void>; notice: string | null; allowedRoles?: string[] }) {
  const [username, setUsername] = useState('')
  const [password, setPassword] = useState('')
  const [show, setShow] = useState(false)
  const [busy, setBusy] = useState(false)
  const [err, setErr] = useState<string | null>(null)

  async function submit(e: FormEvent) {
    e.preventDefault()
    if (!username.trim() || !password) {
      setErr('Enter your username and password.')
      return
    }
    setBusy(true)
    setErr(null)
    try {
      await onLogin(username.trim(), password)
    } catch (e: any) {
      setErr(e?.message ?? String(e))
      setPassword('')
    } finally {
      setBusy(false)
    }
  }

  const field = 'h-10 w-full rounded-lg border border-slate-300 bg-white px-3 text-sm text-slate-900 shadow-sm outline-none transition placeholder:text-slate-400 focus:border-indigo-500 focus:ring-2 focus:ring-indigo-500/20 disabled:opacity-60'
  return (
    <div className="flex min-h-full items-center justify-center bg-gradient-to-br from-slate-50 via-white to-indigo-50 px-4 py-12">
      <div className="w-full max-w-sm">
        <div className="mb-6 flex flex-col items-center text-center">
          <div className="mb-3 flex h-11 w-11 items-center justify-center rounded-xl bg-indigo-600 text-white shadow-sm">
            <Workflow className="h-5 w-5" />
          </div>
          <h1 className="text-xl font-semibold tracking-tight text-slate-900">PMS Workflow Engine</h1>
          <p className="mt-1 text-sm text-slate-500">Sign in to the admin console</p>
        </div>
        <form onSubmit={submit} className="rounded-2xl border border-slate-200 bg-white p-6 shadow-sm" noValidate>
          {notice && !err && <div className="mb-4 rounded-lg bg-amber-50 px-3 py-2 text-xs text-amber-800 ring-1 ring-inset ring-amber-200">{notice}</div>}
          {err && <div role="alert" className="mb-4 rounded-lg bg-rose-50 px-3 py-2 text-xs text-rose-700 ring-1 ring-inset ring-rose-200">{err}</div>}
          <label className="block text-xs font-medium text-slate-700" htmlFor="login-username">Username</label>
          <input id="login-username" name="username" autoComplete="username" autoFocus className={`${field} mt-1`} value={username}
            disabled={busy} onChange={(e) => setUsername(e.target.value)} />
          <label className="mt-4 block text-xs font-medium text-slate-700" htmlFor="login-password">Password</label>
          <div className="relative mt-1">
            <input id="login-password" name="password" type={show ? 'text' : 'password'} autoComplete="current-password" className={`${field} pr-10`}
              value={password} disabled={busy} onChange={(e) => setPassword(e.target.value)} />
            <button type="button" tabIndex={-1} onClick={() => setShow((v) => !v)} aria-label={show ? 'Hide password' : 'Show password'}
              className="absolute inset-y-0 right-0 flex w-10 items-center justify-center text-slate-400 hover:text-slate-600">
              {show ? <EyeOff className="h-4 w-4" /> : <Eye className="h-4 w-4" />}
            </button>
          </div>
          <button type="submit" disabled={busy}
            className="mt-6 flex h-10 w-full items-center justify-center gap-2 rounded-lg bg-indigo-600 text-sm font-medium text-white shadow-sm transition hover:bg-indigo-700 disabled:opacity-70">
            {busy ? <Loader2 className="h-4 w-4 animate-spin" /> : <LockKeyhole className="h-4 w-4" />}
            {busy ? 'Signing in…' : 'Sign in'}
          </button>
        </form>
        <p className="mt-4 text-center text-xs leading-relaxed text-slate-500">
          Access is limited to system administrators{allowedRoles?.length ? ` (${allowedRoles.join(', ')})` : ''}.<br />
          Integrating systems use the API with their own credentials.
        </p>
      </div>
    </div>
  )
}
