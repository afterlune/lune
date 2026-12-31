// "live" points at the current segment only. Once committed, use its history
// identity so resizing and subsequent automatic turns keep the same first row.
export class AnswerScroll {
  anchor = 'live'
  held = false
  manual = false
  private pageOffset = -1

  reset(): void {
    this.anchor = 'live'
    this.held = false
    this.manual = false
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
