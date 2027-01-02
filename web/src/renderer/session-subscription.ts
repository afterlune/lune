import type { AnswerDraft, Pending, RuntimeEvent, RuntimeState, SessionSummary, ViewEntry } from './harness-types'
import type { RuntimeClient } from './runtime'

export function runtimeHasPendingWork(state: RuntimeState): boolean {
  return ['running', 'queued', 'paused'].includes(state.task.status) || state.queue.length > 0
}

export function runtimeHasPausedWork(state: RuntimeState): boolean {
  return state.task.status === 'paused' || state.queue.some((turn) => turn.status === 'paused')
}

export interface ViewPage {
  session: SessionSummary
  state: RuntimeState
  pending?: Pending[]
  cursor: number
  revision: string
  draft?: AnswerDraft
  goal?: RuntimeState['goal']
  completedSourceId?: string
  lastResult?: { executionId: string; status: string }
  entries: ViewEntry[]
  replaceFrom: number
  nextOffset: number
  done: boolean
}

interface SubscriptionView {
  id: string
  base?: ViewPage
  current?(): boolean
}

// Keep the installed view intact until the entire replacement suffix belongs
// to one revision. The first page owns all state outside the timeline.
export async function loadSessionView(client: RuntimeClient, sessionId: string, sub?: SubscriptionView, committedOnly = false): Promise<ViewPage> {
  const params = { sessionId, subscriptionId: sub?.id, ...(committedOnly ? { committedOnly: true } : {}) }
  for (let attempt = 0; ; attempt++) {
    const base = attempt === 0 && sub?.base?.session.id === sessionId ? sub.base : undefined
    try {
      const first = await client.request<ViewPage>('session.view', { ...params, baseRevision: base?.revision })
      const start = first.replaceFrom
      if (first.session?.id !== sessionId || !first.revision || !Number.isSafeInteger(start) || start < 0 ||
          start > (base?.entries.length ?? 0) || first.nextOffset !== start + first.entries.length ||
          (!first.done && !first.entries.length)) throw new Error('Invalid session view.')
      if (first.done && base && start === base.entries.length && !first.entries.length) {
        return { ...first, entries: base.entries }
      }
      const entries = start && base ? base.entries.slice(0, start).concat(first.entries) : first.entries
      let page = first
      while (!page.done) {
        if (sub?.current && !sub.current()) throw new Error('Session subscription closed.')
        const offset = page.nextOffset
        page = await client.request<ViewPage>('session.view', { ...params, offset, revision: first.revision })
        if (page.revision !== first.revision) throw new Error('session view changed while loading')
        if ((page.session?.id && page.session.id !== sessionId) || !page.entries.length || page.nextOffset !== offset + page.entries.length) throw new Error('Invalid session view page.')
        for (const entry of page.entries) entries.push(entry)
      }
      return { ...first, entries, nextOffset: page.nextOffset, done: true }
    } catch (error) {
      if (attempt >= 2 || (sub?.current && !sub.current()) || !String(error).includes('session view changed while loading')) throw error
    }
  }
}

export type StreamStatus = 'syncing' | 'ready' | 'lost' | 'occupied'

interface Handlers {
  status(status: StreamStatus): void
  view(view: ViewPage): void
  commandsChanged(): void
  event(event: RuntimeEvent): void
}

const retryDelays = [250, 500, 1000]
const replayTimeout = 30_000

// Each attach owns a fresh id. Late replies and notifications cannot affect
// another attempt, even if the underlying connection and session are unchanged.
export class SessionSubscription {
  readonly client: RuntimeClient
  readonly sessionId: string
  private readonly handlers: Handlers
  private id = ''
  private connected = false
  private timer?: ReturnType<typeof setTimeout>
  private retries = 0
  private replayed = false
  private cursor = 0
  private backlog?: RuntimeEvent[]
  private backlogBytes = 0
  private overflow = false
  private pending = false
  private flight?: Promise<void>
  private base?: ViewPage

  constructor(client: RuntimeClient, sessionId: string, handlers: Handlers) {
    this.client = client
    this.sessionId = sessionId
    this.handlers = handlers
  }

  start() {
    this.detach()
    this.retries = 0
    void this.attach()
  }

  private bufferEvents() {
    this.backlog = []
    this.backlogBytes = 0
    this.overflow = false
    this.handlers.status('syncing')
  }

  private async attach() {
    const subscriptionId = this.id = crypto.randomUUID()
    this.replayed = false
    this.bufferEvents()
    try {
      const boundary = this.base ? { afterCursor: this.base.cursor } : { fromNow: true }
      await this.client.request('runtime.subscribe', { sessionId: this.sessionId, subscriptionId, ...boundary })
    } catch (error) {
      if ((error as { code?: string })?.code === 'session_in_use') {
        if (this.id !== subscriptionId) return
        try {
          const view = await loadSessionView(this.client, this.sessionId, undefined, true)
          if (this.id !== subscriptionId) return
          this.detach()
          this.base = undefined
          this.handlers.view(view)
          this.handlers.status('occupied')
          return
        } catch {
          if (this.id === subscriptionId) this.fail()
          return
        }
      }
      // The server may have installed the subscription before an RPC timeout.
      this.unsubscribe(subscriptionId)
      if (this.id === subscriptionId) this.fail()
      return
    }
    if (this.id !== subscriptionId) return this.unsubscribe(subscriptionId)
    this.connected = true
    if (!this.replayed) {
      this.timer = setTimeout(() => {
        if (this.id === subscriptionId && !this.replayed) this.fail()
      }, replayTimeout)
    }
    await this.refresh()
  }

  private unsubscribe(subscriptionId: string) {
    void this.client.request('runtime.unsubscribe', { subscriptionId }).catch(() => undefined)
  }

  close() {
    this.detach()
    this.base = undefined
    this.cursor = 0
  }

  private detach() {
    clearTimeout(this.timer)
    const id = this.id
    this.id = ''
    if (this.connected) this.unsubscribe(id)
    this.connected = false
    this.backlog = undefined
    this.flight = undefined
    this.pending = false
  }

  private fail() {
    this.detach()
    const delay = retryDelays[this.retries++]
    if (delay === undefined) {
      this.handlers.status('lost')
      return
    }
    this.handlers.status('syncing')
    this.timer = setTimeout(() => void this.attach(), delay)
  }

  get ready() {
    return this.connected && this.replayed && !this.backlog
  }

  private checkReady() {
    if (!this.ready) return
    this.retries = 0
    this.handlers.status('ready')
  }

  receive(id: string, event: RuntimeEvent) {
    if (!id || id !== this.id) return
    if (event.kind === 'runtime_stream_failed') return this.fail()
    if (event.kind === 'runtime_replay_complete') {
      clearTimeout(this.timer)
      this.replayed = true
      this.checkReady()
      return
    }
    if (this.backlog) {
      if (this.overflow) return
      this.backlogBytes += JSON.stringify(event).length * 2
      if (this.backlog.length >= 2048 || this.backlogBytes > 8 * 1024 * 1024) {
        this.backlog = []
        this.overflow = true
      } else {
        this.backlog.push(event)
      }
      return
    }
    // Commands have a separate snapshot. A newer session.view cursor
    // covers the timeline but cannot acknowledge a command-list change.
    if (event.kind === 'command_started' || event.kind === 'command_finished') {
      this.cursor = Math.max(this.cursor, event.cursor ?? 0)
      this.handlers.commandsChanged()
      return
    }
    if (event.cursor) {
      if (event.cursor <= this.cursor) return
      this.cursor = event.cursor
    }
    this.handlers.event(event)
  }

  refresh(): Promise<void> {
    if (!this.connected) return Promise.resolve()
    if (this.flight) {
      this.pending = true
      return this.flight
    }
    this.flight = this.sync(this.id)
    return this.flight
  }

  private async sync(id: string) {
    let overflows = 0
    let stale = 0
    try {
      do {
        this.pending = false
        if (this.overflow) {
          if (++overflows > 2) return this.fail()
          this.overflow = false
          this.backlogBytes = 0
        }
        const view = await loadSessionView(this.client, this.sessionId, { id, base: this.base, current: () => id === this.id })
        if (id !== this.id) return
        if (this.overflow) {
          this.pending = true
          continue
        }
        if (view.cursor < this.cursor) {
          // Buffer after two overtaken reads so the next snapshot has a fixed
          // cursor to catch up to. A regression against that boundary is a failure.
          if (this.backlog) return this.fail()
          if (++stale === 2) this.bufferEvents()
          this.pending = true
          continue
        }
        stale = 0
        this.base = view
        this.handlers.view(view)
        this.cursor = view.cursor
        const backlog = this.backlog
        if (backlog) {
          this.backlog = undefined
          for (const event of backlog) this.receive(id, event)
          // A buffered change to pending requests needs a fresh view before
          // the user can act on the decisions shown in this one.
          if (this.pending) this.bufferEvents()
          else this.checkReady()
        }
      } while (this.pending && this.id === id)
    } catch {
      if (id === this.id) this.fail()
    } finally {
      if (id === this.id) this.flight = undefined
    }
  }
}
