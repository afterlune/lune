import { useCallback, useEffect, useMemo, useRef, useState } from 'react'
import type { CommandInfo } from './harness-types'
import type { RuntimeClient } from './runtime'

export type LogTarget = { id: string; cursor?: number; tailLines?: number }

export function activeCommand(cmd: CommandInfo) {
  return cmd.status === 'running' || cmd.status === 'stopping'
}

// The selected log and the list can arrive in either order. A running
// snapshot cannot undo a confirmed stop or exit for the same command.
function merge(previous: CommandInfo | undefined, next: CommandInfo) {
  if (previous && (!activeCommand(previous) || (previous.status === 'stopping' && next.status === 'running'))) {
    return previous
  }
  return next
}

export function useCommandList(client: RuntimeClient | null, sessionId: string, visible: boolean) {
  const owner = useMemo(() => ({ client, sessionId }), [client, sessionId])
  const [state, setState] = useState({ owner, commands: [] as CommandInfo[], error: '' })
  const request = useRef<() => void>(() => {})
  const refresh = useCallback(() => request.current(), [])
  const observe = useCallback((cmd: CommandInfo) => {
    if (cmd.session_id !== owner.sessionId) return
    setState(prev => {
      if (prev.owner !== owner) return prev
      const index = prev.commands.findIndex(item => item.id === cmd.id)
      if (index < 0) return { ...prev, commands: [cmd, ...prev.commands] }
      const next = merge(prev.commands[index], cmd)
      if (next === prev.commands[index]) return prev
      const commands = prev.commands.slice()
      commands[index] = next
      return { ...prev, commands }
    })
  }, [owner])

  useEffect(() => {
    setState({ owner, commands: [], error: '' })
    const { client, sessionId } = owner
    if (!client || !sessionId) return
    let closed = false
    let loading = false
    let pending = false
    const load = async () => {
      if (closed) return
      if (loading) { pending = true; return }
      loading = true
      try {
        const list = await client.request<CommandInfo[]>('command.list', { sessionId }) ?? []
        if (closed) return
        setState(prev => {
          if (prev.owner !== owner) return prev
          const known = new Map(prev.commands.map(cmd => [cmd.id, cmd]))
          const rows = list.map(cmd => {
            const previous = known.get(cmd.id)
            known.delete(cmd.id)
            return merge(previous, cmd)
          })
          return { owner, commands: [...known.values(), ...rows], error: '' }
        })
      } catch (err) {
        if (closed) return
        const error = err instanceof Error ? err.message : String(err)
        setState(prev => prev.owner === owner ? { ...prev, error } : prev)
      } finally {
        loading = false
        if (pending && !closed) { pending = false; void load() }
      }
    }
    request.current = load
    return () => {
      closed = true
      request.current = () => {}
    }
  }, [owner])

  const commands = state.owner === owner ? state.commands : []
  const error = state.owner === owner ? state.error : ''
  // Lifecycle events and reconnection drive the badge. Poll for extra
  // progress only while the inspector is visible.
  const poll = visible && commands.some(activeCommand)
  useEffect(() => {
    if (!error && !poll) return
    const timer = window.setInterval(refresh, error ? 3000 : 1500)
    return () => window.clearInterval(timer)
  }, [error, poll, refresh])

  return { commands, error, refresh, observe }
}
