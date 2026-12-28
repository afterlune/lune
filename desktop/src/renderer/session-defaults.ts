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

export interface LastSessionSettings {
  modelProfile?: string
  reasoningEffort?: string
  updatedAt: number
}

export type SessionDefaultsPatch = {
  modelProfile?: string
  reasoningEffort?: string
}

const STORAGE_KEY_PREFIX = 'lune:last-session-settings:v1:'


const memoryStore = new Map<string, LastSessionSettings>()

export function sanitizeLastSessionSettings(raw: unknown): LastSessionSettings | null {
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return null
  const record = raw as Record<string, unknown>
  const next: LastSessionSettings = {
    updatedAt: typeof record.updatedAt === 'number' && Number.isFinite(record.updatedAt) ? record.updatedAt : Date.now(),
  }
  let hasField = false

  if (typeof record.modelProfile === 'string') {
    const trimmed = record.modelProfile.trim()
    if (trimmed) {
      next.modelProfile = trimmed
      hasField = true
    }
  }

  if (Object.prototype.hasOwnProperty.call(record, 'reasoningEffort') && typeof record.reasoningEffort === 'string') {
    if (VALID_REASONING_EFFORTS.has(record.reasoningEffort)) {
      next.reasoningEffort = record.reasoningEffort
      hasField = true
    }
  }

  return hasField ? next : null
}

function readScopeRecord(scopeKey: string): LastSessionSettings | null {
  try {
    if (typeof localStorage !== 'undefined') {
      const raw = localStorage.getItem(`${STORAGE_KEY_PREFIX}${scopeKey}`)
      if (raw) {
        const parsed = sanitizeLastSessionSettings(JSON.parse(raw))
        if (parsed) {
          memoryStore.set(scopeKey, parsed)
          return parsed
        }
      }
    }
  } catch {
    // Ignore storage read errors and fall back to memoryStore.
  }
  return memoryStore.get(scopeKey) ?? null
}

function writeScopeRecord(scopeKey: string, value: LastSessionSettings): void {
  memoryStore.set(scopeKey, value)
  try {
    if (typeof localStorage !== 'undefined') {
      localStorage.setItem(`${STORAGE_KEY_PREFIX}${scopeKey}`, JSON.stringify(value))
    }
  } catch {
    // Ignore storage write errors (e.g. private browsing quota).
  }
}

function mergeScopeRecord(scopeKey: string, patch: SessionDefaultsPatch, updatedAt: number): LastSessionSettings | null {
  const existing = readScopeRecord(scopeKey)
  const merged: LastSessionSettings = {
    ...(existing?.modelProfile ? { modelProfile: existing.modelProfile } : {}),
    ...(existing && Object.prototype.hasOwnProperty.call(existing, 'reasoningEffort') && existing.reasoningEffort !== undefined
      ? { reasoningEffort: existing.reasoningEffort }
      : {}),
    updatedAt,
  }

  if (typeof patch.modelProfile === 'string') {
    const trimmed = patch.modelProfile.trim()
    if (trimmed) {
      merged.modelProfile = trimmed
    }
  }

  if (Object.prototype.hasOwnProperty.call(patch, 'reasoningEffort') && typeof patch.reasoningEffort === 'string') {
    if (VALID_REASONING_EFFORTS.has(patch.reasoningEffort)) {
      merged.reasoningEffort = patch.reasoningEffort
    }
  }

  const sanitized = sanitizeLastSessionSettings(merged)
  if (!sanitized) return null
  writeScopeRecord(scopeKey, sanitized)
  return sanitized
}

// Local clients use the service's workspace settings. Remote connections
// keep their own choices and never inherit another endpoint's profile.
export function loadLastSessionSettings(url: string): LastSessionSettings | null {
  return readScopeRecord(url)
}

export function saveLastSessionSettings(url: string, patch: SessionDefaultsPatch): LastSessionSettings | null {
  return mergeScopeRecord(url, patch, Date.now())
}

export function remotePreferenceScope(url: string, workspaceKey: string): string {
  return JSON.stringify([url, workspaceKey])
}
