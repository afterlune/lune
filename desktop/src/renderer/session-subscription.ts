import type { AnswerDraft, CommandInfo, Pending, RuntimeEvent, RuntimeState, SessionSummary, ViewEntry } from './harness-types'
import type { RuntimeClient } from './runtime'

export interface ViewPage {
  session: SessionSummary
  state: RuntimeState
  pending?: Pending[]
  cursor: number
  revision: string
  draft?: AnswerDraft
  goal?: RuntimeState['goal']
  lastResult?: { executionId: string; status: string }
  entries: ViewEntry[]
  nextOffset: number
  done: boolean
}

export async function loadSessionView(client: RuntimeClient, sessionId: string): Promise<ViewPage> {
  for (let attempt = 0; ; attempt++) {
    try {
      const first = await client.request<ViewPage>('session.view', { sessionId })
      let page = first
      const entries = [...first.entries]
      while (!page.done) {
        const offset = page.nextOffset
        page = await client.request<ViewPage>('session.view', { sessionId, offset, revision: first.revision })
        if (page.revision !== first.revision || page.nextOffset <= offset) throw new Error('Invalid session view page.')
        entries.push(...page.entries)
      }
      return { ...first, entries }
    } catch (error) {
      if (attempt >= 2 || !String(error).includes('session view changed while loading')) throw error
    }
  }
}

export type StreamStatus = 'syncing' | 'ready' | 'lost'

interface Handlers {
  commands(): boolean
  status(status: StreamStatus): void
  view(view: ViewPage, commands: CommandInfo[]): void
  event(event: RuntimeEvent): void
}

const retryDelays = [250, 500, 1000]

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

  constructor(client: RuntimeClient, sessionId: string, handlers: Handlers) {
    this.client = client
    this.sessionId = sessionId
    this.handlers = handlers
  }

  start() {
    this.close()
    this.retries = 0
    void this.attach()
  }

  private async attach() {
    const subscriptionId = this.id = crypto.randomUUID()
    this.handlers.status('syncing')
    this.replayed = false
    this.cursor = 0
    this.backlog = []
    this.backlogBytes = 0
    this.overflow = false
    try {
      await this.client.request('runtime.subscribe', { sessionId: this.sessionId, subscriptionId, fromNow: true })
    } catch {
      if (this.id === subscriptionId) this.fail()
      return
    }
    if (this.id !== subscriptionId) return this.unsubscribe(subscriptionId)
    this.connected = true
    await this.refresh()
  }

  private unsubscribe(subscriptionId: string) {
    void this.client.request('runtime.unsubscribe', { subscriptionId }).catch(() => undefined)
  }

  close() {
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
    this.close()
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
        const [view, commands] = await Promise.all([
          loadSessionView(this.client, this.sessionId),
          this.handlers.commands() ? this.client.request<CommandInfo[]>('command.list', { sessionId: this.sessionId }).catch(() => []) : [],
        ])
        if (id !== this.id) return
        if (this.overflow || view.cursor < this.cursor) {
          // Live traffic may outrun pagination. Yield until the next refresh
          // instead of polling indefinitely while the producer is ahead.
          if (!this.overflow && ++stale > 1 && !this.pending) return
          this.pending = true
          continue
        }
        this.handlers.view(view, commands)
        this.cursor = view.cursor
        const backlog = this.backlog
        if (backlog) {
          this.backlog = undefined
          for (const event of backlog) this.receive(id, event)
          this.checkReady()
        }
      } while (this.pending && this.id === id)
    } catch {
      if (id === this.id) this.fail()
    } finally {
      if (id === this.id) this.flight = undefined
    }
  }
}
