export type ConfigDocument = Record<string, unknown>

export type MCPServerSummary = {
  transport: 'stdio' | 'streamable-http'
  command?: string
  args?: string[]
  envKeys?: string[]
  inheritEnv?: string[]
  toolOverrides?: Record<string, string>
  url?: string
  clientMetadataURL?: string
}

export type ConfigView = {
  document: ConfigDocument
  savedKeys: string[]
  availableCredentials?: string[]
  hasMCP: boolean
  mcpServers?: Record<string, MCPServerSummary>
  canSaveSecrets: boolean
  secretStorage?: 'encrypted' | 'memory' | 'legacy-plain' | 'sqlite'
  inheritedProfiles: string[]
}

export type ConfigImport = {
  id: string
  document: ConfigDocument
  suppliedKeys: string[]
  unresolvedKeys: string[]
  hasMCP: boolean
}

export type SavedConnection = {
  mode: 'local' | 'remote'
  address: string
  name: string
  remembered: boolean
}

export type WorkspaceSessionRecord = {
  sessionId: string
  workspaceId: string
  title: string
  archived: boolean
  createdAt: number
  updatedAt: number
  lastOpenedAt: number
  taskStatus?: string
  executionId?: string
  queueCount?: number
}

export type WorkspaceRecord = {
  id: string
  path: string
  name: string
  isOpen: boolean
  lastSessionId: string
  createdAt: number
  updatedAt: number
  lastOpenedAt: number
  sessions?: WorkspaceSessionRecord[]
}

export type DesktopConnectionOptions =
  | { mode: 'local'; workspace: string }
  | { mode: 'remote'; url: string; token: string; name?: string; rememberToken?: boolean }

export type ProviderTestInput = {
  provider: string
  protocol: 'responses' | 'chat-completions' | 'anthropic-messages' | 'gemini-native'
  baseURL: string
  apiKey?: string
  apiKeyEnv?: string
}

export type ProviderModelInfo = {
  id: string
  displayName?: string
  contextWindow?: number
  maxOutputTokens?: number
  supportsInputImages?: boolean
  supportsInputAudio?: boolean
  supportsInputVideo?: boolean
}

export type ProviderTestResult = {
  ok: boolean
  durationMs: number
  modelCount?: number
  models?: ProviderModelInfo[]
  error?: string
}
export type { UiPreferences } from './ui-preferences.js'

export interface SaveConfigResult {
  reloaded?: boolean
  hotReloaded?: boolean
  reloadPending?: boolean
  requiresReconnect?: boolean
  reconnectError?: string
  mcpWarnings?: string[]
  initial?: string
  needsSetup?: boolean
}
