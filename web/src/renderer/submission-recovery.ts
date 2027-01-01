import type { RuntimeClient, RuntimeConnection } from './runtime'

export type SubmissionRef = { id: string; source: string; action: string }
type Receipt = { status: 'unknown' | 'unavailable' } | { status: 'accepted'; sessionId: string; executionId: string }
type Notice = SubmissionRef & Receipt
const actions = new Set(['turn.submit', 'turn.replaceHistory', 'review.start', 'diagnosis.start', 'turn.implementPlan', 'analysis.apply'])

// Scope by authenticated workspace and endpoint, never by a credential.
// Strip URL userinfo, query and fragment before deriving the storage key.
export async function recoveryScope(options: RuntimeConnection, workspaceKey: string): Promise<string> {
  if (!workspaceKey) return ''
  const url = new URL(options.url)
  const input = JSON.stringify([options.mode, url.origin, url.pathname, workspaceKey])
  const bytes = await crypto.subtle.digest('SHA-256', new TextEncoder().encode(input))
  return 'lune:pending:' + Array.from(new Uint8Array(bytes), b => b.toString(16).padStart(2, '0')).join('') + ':'
}

// Each action has one storage key, so windows cannot lose one another's
// entries in a read-modify-write. No request payload enters this store.
export class SubmissionRecovery {
  private readonly client: RuntimeClient | null
  private readonly prefix: string
  private listeners = new Set<() => void>()
  private notices: Notice[] = []
  private store?: Storage
  private checking = new Map<string, symbol>()
  private live = new Set<string>()
  private readonly acknowledge: (id: string) => void
  private unavailable = false

  constructor(client: RuntimeClient | null, prefix: string, acknowledge: (id: string) => void, storage?: Storage) {
    this.prefix = prefix
    this.client = client
    this.acknowledge = acknowledge
    if (client && prefix) {
      try { this.store = storage ?? localStorage } catch { this.unavailable = true }
    }
  }

  snapshot = () => this.notices
  subscribe = (fn: () => void) => {
    this.listeners.add(fn)
    return () => { this.listeners.delete(fn) }
  }
  get storageUnavailable() { return this.unavailable }

  private update(id: string, notice?: Notice) {
    this.notices = this.notices.filter(n => n.id !== id)
    if (notice) this.notices.push(notice)
    for (const fn of this.listeners) fn()
  }

  private remove(id: string) {
    try { this.store?.removeItem(this.prefix + id) } catch { this.unavailable = true }
  }

  dismiss(id: string) {
    this.checking.delete(id)
    this.remove(id)
    this.acknowledge(id)
    this.update(id)
  }

  async track<T>(source: string, action: string, id: string, send: () => Promise<T>): Promise<T> {
    if (!this.prefix) return send()
    const ref = { source, action, id }
    this.checking.delete(id)
    this.live.add(id)
    try { this.store?.setItem(this.prefix + id, JSON.stringify(ref)) }
    catch { this.unavailable = true; this.update(id) }
    try {
      const result = await send()
      if (action === 'turn.submit') {
        const reply = result as { executionId?: unknown; sessionId?: unknown } | null
        if (typeof reply?.executionId !== 'string' || !reply.executionId ||
            (reply.sessionId && reply.sessionId !== source)) {
          throw new Error('Invalid submission acknowledgement.')
        }
      }
      this.dismiss(id)
      return result
    } catch (error) {
      this.live.delete(id)
      void this.check(ref)
      throw error
    } finally {
      this.live.delete(id)
    }
  }

  async scan() {
    const refs: SubmissionRef[] = []
    const store = this.store
    if (!store) return
    try {
      for (let i = 0; i < store.length; i++) {
        const key = store.key(i)
        if (!key?.startsWith(this.prefix)) continue
        try {
          const ref = JSON.parse(store.getItem(key) ?? 'null')
          if (typeof ref?.id === 'string' && ref.id && key === this.prefix + ref.id && typeof ref.source === 'string' && ref.source && actions.has(ref.action)) {
            refs.push({ id: ref.id, source: ref.source, action: ref.action })
          }
        } catch { /* A malformed record cannot identify a safe lookup. */ }
      }
    } catch { this.unavailable = true; this.update('') }
    for (const ref of refs) await this.check(ref)
  }

  async check({ source, action, id }: SubmissionRef) {
    if (!this.client || !this.prefix || this.checking.has(id) || this.live.has(id)) return
    const check = Symbol()
    this.checking.set(id, check)
    let receipt: Receipt = { status: 'unknown' }
    try {
      const value = await this.client.request<Receipt>('turn.lookupSubmission', { sourceSessionId: source, submissionId: id })
      if (value?.status === 'accepted' && typeof value.sessionId === 'string' && value.sessionId &&
          typeof value.executionId === 'string' && value.executionId && (action !== 'turn.submit' || value.sessionId === source)) {
        receipt = { status: 'accepted', sessionId: value.sessionId, executionId: value.executionId }
      } else if (value?.status === 'unavailable') receipt = { status: 'unavailable' }
    } catch { /* A disconnected or timed-out lookup is inconclusive. */ }
    // A retry or dismissal may have settled this exact ID during the read.
    if (this.checking.get(id) !== check) return
    this.checking.delete(id)
    if (receipt.status === 'accepted') {
      this.remove(id)
      this.acknowledge(id)
    }
    this.update(id, { id, source, action, ...receipt })
  }
}
