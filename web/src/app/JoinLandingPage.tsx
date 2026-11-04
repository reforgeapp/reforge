import { useEffect, useState, type FormEvent } from 'react'
import { ReforgeAPIError, apiRequest } from '../api/client'
import { useSession } from './query'
import '../styles/invite.css'
import { BrandMark } from '../components/BrandMark'

function takeJoinToken() {
  if (typeof window === 'undefined' || window.location.pathname !== '/join') return ''
  const token = new URLSearchParams(window.location.hash.slice(1)).get('token')
  if (token === null) return ''
  window.history.replaceState(window.history.state, '', `${window.location.pathname}${window.location.search}`)
  return token
}

let pendingJoinToken = takeJoinToken()

type Status = 'ready' | 'starting' | 'retry' | 'invalid'

export function JoinLandingPage() {
  const session = useSession()
  const [token, setToken] = useState(() => pendingJoinToken)
  const [cookiePending, setCookiePending] = useState(false)
  const [checkedPending, setCheckedPending] = useState(false)
  const [status, setStatus] = useState<Status>('ready')

  useEffect(() => {
    const onHashChange = () => {
      const next = takeJoinToken()
      if (next) { setToken(next); setStatus('ready') }
    }
    const onPageShow = (event: PageTransitionEvent) => { if (event.persisted) setStatus(current => current === 'starting' ? 'ready' : current) }
    window.addEventListener('hashchange', onHashChange)
    window.addEventListener('pageshow', onPageShow)
    return () => {
      pendingJoinToken = ''
      window.removeEventListener('hashchange', onHashChange)
      window.removeEventListener('pageshow', onPageShow)
    }
  }, [])

  useEffect(() => {
    if (!session.data || token) { setCheckedPending(true); return }
    let cancelled = false
    setCheckedPending(false)
    void apiRequest<{ pending: boolean }>('/auth/join/pending')
      .then(result => { if (!cancelled) { setCookiePending(result.pending); setCheckedPending(true) } })
      .catch(() => { if (!cancelled) { setCookiePending(false); setCheckedPending(true) } })
    return () => { cancelled = true }
  }, [session.data, token])

  const hasInvite = Boolean(token) || cookiePending
  const accept = async (event: FormEvent<HTMLFormElement>) => {
    event.preventDefault()
    if (!hasInvite || status === 'starting' || session.isLoading) return
    setStatus('starting')
    try {
      if (session.data?.csrf_token) {
        const result = await apiRequest<{ org_id: string }>('/auth/join/redeem', {
          method: 'POST',
          headers: { 'Content-Type': 'application/json' },
          body: JSON.stringify(token ? { token } : {}),
        }, session.data.csrf_token)
        pendingJoinToken = ''
        window.location.assign(`/org/${encodeURIComponent(result.org_id)}/overview`)
        return
      }
      const result = await apiRequest<{ authorization_url: string }>('/auth/join', {
        method: 'POST',
        body: new URLSearchParams({ token }),
      })
      const target = new URL(result.authorization_url, window.location.origin)
      if (target.origin !== window.location.origin) throw new Error('invalid authorization URL')
      pendingJoinToken = ''
      window.location.assign(target.pathname + target.search)
    } catch (reason) {
      if (reason instanceof ReforgeAPIError && !reason.retryable && reason.status < 500 && reason.status !== 429) {
        pendingJoinToken = ''
        setToken('')
        setCookiePending(false)
        setStatus('invalid')
        return
      }
      setStatus('retry')
    }
  }

  return <main className="invite-page">
    <section className="invite-card" aria-labelledby="join-title">
      <a className="invite-brand" href="/" aria-label="Reforge home"><BrandMark /><span>Reforge</span></a>
      <h1 id="join-title">Accept invitation</h1>
      {(session.isLoading || (session.data && !token && !checkedPending)) ? <p>Checking invitation…</p> : !hasInvite ? <>
        <p role="alert">{status === 'invalid' ? 'Invitation is invalid, expired, already used, or for another email address.' : 'Invitation link is missing or invalid.'}</p>
        <a className="button" href="/sign-in">Sign in</a>
      </> : <form onSubmit={accept}>
        {status === 'retry' && <p className="invite-error" role="alert">Invitation could not be accepted.</p>}
        <button className="button button-primary" type="submit" disabled={status === 'starting'}>{status === 'starting' ? 'Continuing…' : status === 'retry' ? 'Retry' : 'Accept invitation'}</button>
      </form>}
    </section>
  </main>
}
