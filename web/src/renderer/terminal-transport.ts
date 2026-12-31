export type TerminalTarget = { wsUrl: string; token: string }

export interface TerminalTransport {
  write(data: string | Uint8Array): void
  resize(cols: number, rows: number): void
  close(): void
  onData(cb: (data: Uint8Array) => void): () => void
  onExit(cb: (code: number) => void): () => void
  onError(cb: (message: string) => void): () => void
}

function base64URL(value: string): string {
  const bytes = new TextEncoder().encode(value)
  let binary = ''
  for (const byte of bytes) binary += String.fromCharCode(byte)
  return btoa(binary).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/g, '')
}

export function terminalTargetKey(target: TerminalTarget | null | undefined): string {
  if (!target) return ''
  return target.wsUrl
}

export async function createTerminalTransport(
  target: TerminalTarget,
  cols: number,
  rows: number,
): Promise<TerminalTransport> {
  const dataListeners = new Set<(data: Uint8Array) => void>()
  const exitListeners = new Set<(code: number) => void>()
  const errorListeners = new Set<(message: string) => void>()

  const endpoint = new URL(target.wsUrl)
  endpoint.searchParams.set('cols', String(Math.max(20, Math.round(cols))))
  endpoint.searchParams.set('rows', String(Math.max(5, Math.round(rows))))

  const socket = new WebSocket(endpoint, [
    'lune-terminal.v1',
    `lune-terminal-auth.${base64URL(target.token)}`,
  ])
  socket.binaryType = 'arraybuffer'

  let closed = false
  let exitedNotified = false
  const encoder = new TextEncoder()

  await new Promise<void>((resolve, reject) => {
    const timer = window.setTimeout(() => reject(new Error('Terminal connection timed out.')), 12_000)
    socket.addEventListener('open', () => {
      window.clearTimeout(timer)
      resolve()
    }, { once: true })
    socket.addEventListener('error', () => {
      window.clearTimeout(timer)
      reject(new Error('Could not connect to workspace terminal.'))
    }, { once: true })
  })

  socket.addEventListener('message', (event) => {
    if (closed) return
    if (event.data instanceof ArrayBuffer) {
      const bytes = new Uint8Array(event.data)
      for (const cb of dataListeners) cb(bytes)
      return
    }
    if (typeof event.data === 'string') {
      try {
        const msg = JSON.parse(event.data) as { type?: string; code?: number; message?: string }
        if (msg.type === 'exit' && !exitedNotified) {
          exitedNotified = true
          const code = typeof msg.code === 'number' ? msg.code : 0
          for (const cb of exitListeners) cb(code)
        } else if (msg.type === 'error' && msg.message) {
          for (const cb of errorListeners) cb(msg.message)
        }
      } catch { /* ignore non-json text */ }
    }
  })

  socket.addEventListener('close', (event) => {
    if (closed || exitedNotified) return
    exitedNotified = true
    const code = event.code === 1000 ? 0 : event.code
    for (const cb of exitListeners) cb(code)
  })

  socket.addEventListener('error', () => {
    if (closed) return
    for (const cb of errorListeners) cb('Terminal WebSocket error.')
  })

  return {
    write(data) {
      if (closed || socket.readyState !== WebSocket.OPEN) return
      const payload = typeof data === 'string' ? encoder.encode(data) : new Uint8Array(data)
      socket.send(payload)
    },
    resize(nextCols, nextRows) {
      if (closed || socket.readyState !== WebSocket.OPEN) return
      socket.send(JSON.stringify({ type: 'resize', cols: nextCols, rows: nextRows }))
    },
    close() {
      if (closed) return
      closed = true
      if (socket.readyState < WebSocket.CLOSING) {
        try { socket.send(JSON.stringify({ type: 'close' })) } catch { /* ignore */ }
        socket.close(1000, 'Terminal closed')
      }
      dataListeners.clear()
      exitListeners.clear()
      errorListeners.clear()
    },
    onData(cb) {
      dataListeners.add(cb)
      return () => dataListeners.delete(cb)
    },
    onExit(cb) {
      exitListeners.add(cb)
      return () => exitListeners.delete(cb)
    },
    onError(cb) {
      errorListeners.add(cb)
      return () => errorListeners.delete(cb)
    },
  }
}
