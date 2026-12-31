import type { ModelOption, RuntimeEvent, RuntimeState, SessionSummary, UsageRecord, UsageTotals } from './harness-types'

export function formatTokenCount(value: number | undefined | null): string {
  if (value === undefined || value === null || !Number.isFinite(value) || value <= 0) return '0'
  const n = Math.max(0, value)
  if (n < 1_000) return String(Math.round(n))
  if (n >= 999_950) {
    const m = Math.round((n / 1_000_000) * 10) / 10
    return `${Number.isInteger(m) ? m.toFixed(0) : m.toFixed(1)}M`
  }
  const k = Math.round((n / 1_000) * 10) / 10
  return `${Number.isInteger(k) ? k.toFixed(0) : k.toFixed(1)}K`
}

export function compactionSize(backend?: string, before?: number, after?: number): string {
  if (!before || before <= 0 || !after || after <= 0) return ''
  return `${formatTokenCount(before)} → ${backend === 'server' ? '~' : ''}${formatTokenCount(after)}`
}

export function cachePercent(totals: UsageTotals | undefined): number | null {
  if (!totals || totals.input <= 0 || totals.cache_input !== totals.input ||
    totals.cached < 0 || totals.cached > totals.input) return null
  return Math.round((totals.cached / totals.input) * 100)
}

export function formatCachedInput(tokens: number, percent: number | null): string {
  return percent === null ? '—' : `${formatTokenCount(tokens)} (${percent}%)`
}

export function isLeadMainUsage(agentId?: string, purpose?: string): boolean {
  const agent = (agentId ?? '').trim()
  if (agent !== '' && agent !== 'lead') return false
  const p = (purpose ?? '').trim()
  return p === '' || p === 'main'
}

export function latestLeadUsageRecord(records?: UsageRecord[]): UsageRecord | undefined {
  return latestInputRecord(records, true)
}

export function latestInputRecord(records?: UsageRecord[], leadOnly = false): UsageRecord | undefined {
  if (!records) return undefined
  for (let i = records.length - 1; i >= 0; i--) {
    const record = records[i]
    if (leadOnly && !isLeadMainUsage(record.agent_id, record.purpose)) continue
    if ((record.usage?.input_tokens ?? 0) > 0 || (record.estimated_input_tokens ?? 0) > 0) return record
  }
  return undefined
}

// A request ordinal belongs to the whole session, even when the loaded
// records are just the last page. Never infer it from the page length.
export function applyUsageEvent(session: SessionSummary, event: RuntimeEvent): SessionSummary {
  const update = event.usageUpdate
  if (!update || update.record.request <= (session.sessionUsage?.requests ?? 0)) return session
  const { record, agent } = update
  const replacesEstimate = isLeadMainUsage(record.agent_id, record.purpose) &&
    ((record.usage?.input_tokens ?? 0) > 0 || (record.estimated_input_tokens ?? 0) > 0)
  const key = record.agent_id ?? ''
  const speeds = { ...session.agentUsage?.[key]?.speeds }
  if (agent.speed?.version === 3) {
    speeds[[agent.speed.provider ?? '', agent.speed.model ?? ''].join('\u0000')] = agent.speed
  }
  return {
    ...session,
    contextEstimate: replacesEstimate ? undefined : session.contextEstimate,
    sessionUsage: update.session,
    taskUsage: update.task,
    agentUsage: { ...session.agentUsage, [key]: { ...agent, speeds } },
    usageRequests: [...(session.usageRequests ?? []), record].slice(-update.recentLimit),
  }
}

export interface LiveContextOverride {
  afterTokens?: number
  compactingSince?: number
}

export interface SessionUsageMetrics {
  hasUsage: boolean
  input: number
  output: number
  cached: number
  cachePct: number | null
  reasoning: number
  total: number
  usedContext: number
  contextWindow: number
  outputLimit: number
  contextPct: number
  compactingSince?: number
}

export function deriveSessionUsageMetrics(params: {
  session: SessionSummary | null
  runtime: RuntimeState
  role?: { context_window?: number; max_output_tokens?: number }
  modelOption?: ModelOption
  liveContext?: LiveContextOverride
}): SessionUsageMetrics {
  const { session, runtime, modelOption, liveContext } = params
  const usage = session?.sessionUsage
  const input = usage?.input ?? 0
  const output = usage?.output ?? 0
  const cached = usage?.cached ?? 0
  const reasoning = usage?.reasoning ?? 0
  const total = usage?.total ?? 0
  const cachePct = cachePercent(usage)
  const latestLead = latestLeadUsageRecord(session?.usageRequests)
  const leadInput = latestLead
    ? ((latestLead.usage?.input_tokens ?? 0) > 0 ? (latestLead.usage?.input_tokens ?? 0) : (latestLead.estimated_input_tokens ?? 0))
    : 0
  let usedContext = 0
  const estimate = liveContext?.afterTokens ?? session?.contextEstimate
  if (estimate && estimate > 0) usedContext = estimate
  else if (latestLead) usedContext = leadInput
  else if (usage && usage.requests === 1 && usage.input > 0) usedContext = usage.input
  else if (usage && (usage.estimated_input ?? 0) > 0) usedContext = usage.estimated_input ?? 0
  const configured = params.role ? params.role.context_window : session?.settings.contextWindow
  const matchingHistory = !modelOption || latestLead?.model_profile === modelOption.profile
  const contextWindow = runtime.task.contextWindow || configured || modelOption?.contextWindow || (matchingHistory && latestLead?.context_window) || 0
  const configuredOutput = params.role ? params.role.max_output_tokens : session?.settings.maxOutputTokens
  const outputLimit = runtime.task.maxOutputTokens || configuredOutput || modelOption?.maxOutputTokens || 0
  const contextPct = contextWindow > 0 ? Math.min(100, Math.round((usedContext / contextWindow) * 100)) : 0
  const compactingSince = liveContext?.compactingSince
  const hasUsage = Boolean(usage && (usage.requests > 0 || input > 0 || output > 0 || total > 0 || cached > 0)) || usedContext > 0 || compactingSince !== undefined
  return { hasUsage, input, output, cached, cachePct, reasoning, total, usedContext, contextWindow, outputLimit, contextPct, compactingSince }
}

export function compactionElapsed(startedAt: number, now: number): string {
  const seconds = Math.max(0, Math.floor((now - startedAt) / 1000))
  const hours = Math.floor(seconds / 3600)
  const minutes = Math.floor(seconds / 60) % 60
  return [hours && `${hours}h`, minutes && `${minutes}m`, (seconds < 60 || seconds % 60) && `${seconds % 60}s`].filter(Boolean).join(' ')
}
