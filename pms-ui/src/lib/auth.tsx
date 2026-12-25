// Auth-aware shell. Reads GET /api/v1/config: when keycloak_enabled is false
// the app loads straight into the workspace (backend injects a dev user);
// otherwise an OIDC Authorization Code + PKCE login against Keycloak is
// performed with oidc-client-ts and the access token is attached to calls.
import { createContext, useContext, useEffect, useMemo, useState, type ReactNode } from 'react'
import { UserManager, WebStorageStateStore, type User } from 'oidc-client-ts'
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

export function AuthProvider({ children }: { children: ReactNode }) {
  const [config, setConfig] = useState<PublicConfig | null>(null)
  const [principal, setPrincipal] = useState<Principal | null>(null)
  const [mgr, setMgr] = useState<UserManager | null>(null)
  const [error, setError] = useState<string | null>(null)

  useEffect(() => {
    let cancelled = false
    ;(async () => {
      try {
        const cfg = await api.config()
        if (cancelled) return
        setConfig(cfg)
        if (cfg.keycloak_enabled) {
          const m = new UserManager({
            authority: `${cfg.keycloak.url.replace(/\/$/, '')}/realms/${cfg.keycloak.realm}`,
            client_id: cfg.keycloak.client_id,
            redirect_uri: `${window.location.origin}/auth/callback`,
            post_logout_redirect_uri: window.location.origin,
            response_type: 'code',
            scope: 'openid profile email',
            automaticSilentRenew: true,
            userStore: new WebStorageStateStore({ store: window.localStorage }),
          })
          setMgr(m)
          let user: User | null = null
          if (window.location.pathname === '/auth/callback') {
            user = await m.signinRedirectCallback()
            const back = (user.state as string) || '/'
            window.history.replaceState({}, '', back)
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
        } else {
          setTokenProvider(null)
        }
        const me = await api.me()
        if (!cancelled) setPrincipal(me.principal)
      } catch (e: any) {
        if (!cancelled) setError(e?.message ?? String(e))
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
      if (mgr) void mgr.signoutRedirect()
    },
  }), [config, principal, mgr])

  if (error) {
    return (
      <div className="flex h-full items-center justify-center p-8">
        <div className="max-w-md rounded-xl border border-rose-200 bg-white p-6 shadow-sm">
          <h1 className="text-lg font-semibold text-rose-700">Cannot reach the workflow engine</h1>
          <p className="mt-2 text-sm text-slate-600">{error}</p>
          <p className="mt-3 text-xs text-slate-500">Is the backend running on :8080? (cd pms-back &amp;&amp; go run ./cmd/server)</p>
          <button className="mt-4 rounded-md bg-slate-900 px-3 py-1.5 text-sm text-white" onClick={() => window.location.reload()}>Retry</button>
        </div>
      </div>
    )
  }
  if (!principal) {
    return <div className="flex h-full items-center justify-center text-sm text-slate-500">Loading workspace…</div>
  }
  // The UI is for system administrators. The backend enforces the same rule
  // (tokens of the UI client without an allowed role get 403); this screen
  // explains it instead of showing a broken workspace.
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
