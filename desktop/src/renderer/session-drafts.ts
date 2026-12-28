import type { Attachment } from './attachments'
import type { RuntimeConnection } from './runtime'

export type QueuedInput = { input: string; version: string; attachmentNames?: string[] }
export type QueueEdit = QueuedInput & { executionId: string; clearAttachments?: boolean }

interface Draft {
  text: string
  attachments: Attachment[]
  reading?: boolean
  sending?: boolean
  error?: string
  retry?: { key: string; id: string; mode: string }
  edit?: QueueEdit
}

// An asynchronous action retains its original draft even when the user
// switches tabs, reconnects, or forgets the session while it is in flight.
export class SessionDraft {
  private value: Draft = { text: '', attachments: [] }
  private listeners = new Set<() => void>()

  snapshot = () => this.value
  subscribe = (notify: () => void) => {
    this.listeners.add(notify)
    return () => { this.listeners.delete(notify) }
  }
  update = (patch: Partial<Draft>) => {
    this.value = { ...this.value, ...patch }
    for (const notify of this.listeners) notify()
  }
  setText = (next: string | ((text: string) => string)) => {
    this.update({ text: typeof next === 'function' ? next(this.value.text) : next })
  }
  setFiles = (next: Attachment[] | ((files: Attachment[]) => Attachment[])) => {
    this.update({ attachments: typeof next === 'function' ? next(this.value.attachments) : next })
  }
}

export function draftScope(connection: RuntimeConnection | null, workspaceId: string): string {
  if (!connection) return ''
  return JSON.stringify([connection.mode, connection.mode === 'local' ? connection.workspace : connection.url, workspaceId])
}

// The owner lives only for this window. Never serialize file data or credentials.
export class SessionDrafts {
  // An unacknowledged action keeps its ID across transport reconnects.
  // Only an acknowledged action can be run again with a fresh identity.
  private actions = new Map<string, string>()

  async submit<T>(scope: string, source: string, action: string, execution: string, option: string, send: (id: string) => Promise<T>): Promise<T> {
    const key = JSON.stringify([scope, source, action, execution, option])
    const id = this.actions.get(key) ?? crypto.randomUUID()
    this.actions.set(key, id)
    const result = await send(id)
    if (this.actions.get(key) === id) this.actions.delete(key)
    return result
  }

  acknowledge(id: string) {
    for (const [key, value] of this.actions) if (value === id) this.actions.delete(key)
  }

  private byScope = new Map<string, Map<string, SessionDraft>>()

  forSession(scope: string, session: string): SessionDraft {
    if (!scope || !session) return new SessionDraft()
    let sessions = this.byScope.get(scope)
    if (!sessions) {
      sessions = new Map()
      this.byScope.set(scope, sessions)
    }
    let draft = sessions.get(session)
    if (!draft) {
      draft = new SessionDraft()
      sessions.set(session, draft)
    }
    return draft
  }

  forget(scope: string, session?: string) {
    if (session) this.byScope.get(scope)?.delete(session)
    else this.byScope.delete(scope)
  }
}
