import type { TimelineEntry } from './harness-types'

// "live" points at the current segment only. Once committed, use its history
// identity so resizing and subsequent automatic turns keep the same first row.
export class AnswerScroll {
  anchor = 'live'
  held = false
  manual = false
  // The next task may start before session.history returns the previous reply.
  private pending?: { text: string; baseline: string }
  private pageOffset = -1

  reset(): void {
    this.anchor = 'live'
    this.held = false
    this.manual = false
    this.pending = undefined
    this.pageOffset = -1
  }

  toBottom(): void {
    this.reset()
    this.anchor = ''
  }

  nextSegment(): void {
    if (this.held && this.anchor !== 'live') return
    this.anchor = 'live'
    this.held = false
    this.pageOffset = -1
  }

  commit(id: string): void {
    if (this.anchor !== 'live') return
    this.anchor = id
    if (!id) this.held = false
  }

  retain(text: string, baseline: string): boolean {
    if (!text || !this.held || this.anchor !== 'live') return false
    this.anchor = 'pending'
    this.pending = { text: text.trim(), baseline }
    return true
  }

  reconcile(entries: TimelineEntry[]): void {
    if (!this.pending) return
    const { text, baseline } = this.pending
    const start = baseline ? entries.findIndex(e => e.id === baseline) : -1
    const reply = entries.find((e, i) => i > start && e.kind === 'message' && e.role === 'assistant' && e.text.trim() === text)
    this.anchor = reply?.id ?? 'live'
    this.held = Boolean(reply)
    this.pending = undefined
  }

  firstRow(scroller: HTMLElement): number | undefined {
    if (!this.anchor) return undefined
    const body = scroller.querySelector<HTMLElement>(`[data-answer-id="${CSS.escape(this.anchor)}"] .markdown-body`)
    if (!body) return undefined
    return scroller.scrollTop + body.getBoundingClientRect().top - scroller.getBoundingClientRect().top
  }

  scrolled(top: number, bottom: number, firstRow?: number): void {
    if (!this.manual) return
    if (bottom - top <= 1) this.toBottom()
    else this.pageOffset = this.held && firstRow !== undefined ? top - firstRow : -1
  }

  target(bottom: number, firstRow: number | undefined, current: number): number {
    if (this.manual) {
      return this.pageOffset >= 0 && firstRow !== undefined ? Math.min(firstRow + this.pageOffset, bottom) : current
    }
    if (firstRow === undefined) return this.held ? current : bottom
    const top = Math.max(0, firstRow)
    this.held = bottom > top + 1
    return Math.min(bottom, top)
  }
}
