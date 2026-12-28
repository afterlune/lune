export const VALID_REASONING_EFFORTS = new Set([
  '',
  'none',
  'minimal',
  'low',
  'medium',
  'high',
  'xhigh',
  'max',
])

interface LastSessionSettings {
  modelProfile?: string
  reasoningEffort?: string
}

// Each remote preference is a separate storage key. A tab writing effort
// cannot replace a model selected concurrently in another window.
const memory = new Map<string, string>()
const key = (scope: string, field: keyof LastSessionSettings) => 'lune:remote:' + field + ':' + scope

function read(name: string): string | undefined {
  try {
    if (typeof localStorage !== 'undefined') return localStorage.getItem(name) ?? undefined
  } catch { /* Storage can be unavailable in private browsing. */ }
  return memory.get(name)
}

function write(name: string, value: string): boolean {
  memory.set(name, value)
  try {
    if (typeof localStorage === 'undefined') return false
    localStorage.setItem(name, value)
    return true
  } catch {
    return false
  }
}

export function loadLastSessionSettings(scope: string): LastSessionSettings | null {
  const modelProfile = read(key(scope, 'modelProfile'))?.trim() || undefined
  const effort = read(key(scope, 'reasoningEffort'))
  const reasoningEffort = effort !== undefined && VALID_REASONING_EFFORTS.has(effort) ? effort : undefined
  return modelProfile || reasoningEffort !== undefined ? { modelProfile, reasoningEffort } : null
}

export function saveLastSessionSettings(scope: string, patch: LastSessionSettings): boolean {
  let persisted = true
  const profile = patch.modelProfile?.trim()
  if (profile) persisted = write(key(scope, 'modelProfile'), profile)
  if (patch.reasoningEffort !== undefined && VALID_REASONING_EFFORTS.has(patch.reasoningEffort)) {
    persisted = write(key(scope, 'reasoningEffort'), patch.reasoningEffort) && persisted
  }
  return persisted
}

export function remotePreferenceScope(url: string, workspaceKey: string): string {
  return JSON.stringify([url, workspaceKey])
}
