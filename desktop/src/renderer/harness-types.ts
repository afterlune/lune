export type JsonObject = Record<string, unknown>

export type GoalStatus = 'active' | 'paused' | 'blocked' | 'budget_limited' | 'complete'

export interface Goal {
  id: string
  revision: number
  objective: string
  status: GoalStatus
  token_budget?: number
  tokens_used: number
  cached_tokens: number
  estimated?: boolean
  run_milliseconds: number
  stop_reason?: string
  empty_turns?: number
  created_at: string
  updated_at: string
}

export interface RequestTiming {
  requestDurationMs?: number
  ttftMs?: number
  generationDurationMs?: number
  generationTokens?: number
  estimated?: boolean
}

export interface GenerationMetrics {
  provider?: string
  model?: string
  valid?: number
  skipped?: number
  version?: number
  executionId: string
  requests: number
  outputTokens: number
  reasoningTokens: number
  generationTPS?: number
  throughputTPS?: number
  averageTTFTMs?: number
  ttftSamples?: number
  estimated?: boolean
}

export interface UsageTotals {
  unconfirmed?: number
  speeds?: Record<string, GenerationMetrics>
  speed?: GenerationMetrics
  requests: number
  measured: number
  input: number
  estimated_input?: number
  output: number
  reasoning: number
  total: number
  cached: number
  cache_input?: number
  cache_creation?: number
  cache_write?: number
}

export interface ModelUsage {
  input_tokens?: number
  input_tokens_details?: {
    cached_tokens?: number
    cache_reported?: boolean
    cache_creation_tokens?: number
    cache_write_tokens?: number
  }
  output_tokens?: number
  output_tokens_details?: {
    reasoning_tokens?: number
  }
  total_tokens?: number
}

export interface UsageRecord {
  failed?: boolean
  execution_id?: string
  timing?: RequestTiming
  request_id?: string
  request_attempt?: number
  request_changes?: string[]
  request: number
  usage?: ModelUsage
  estimated_input_tokens?: number
  available: boolean
  context_window?: number
  agent_id?: string
  purpose?: string
  provider?: string
  model_profile?: string
  model?: string
}

export interface SessionSummary {
  id: string
  updatedAt: string
  dataVersion?: number
  title: string
  archived: boolean
  requiresRebind?: boolean
  sessionUsage?: UsageTotals
  taskUsage?: UsageTotals
  agentUsage?: Record<string, UsageTotals>
  agentUsageComplete?: boolean
  usageRequests?: UsageRecord[]
  analysis?: AnalysisMetadata
  settings: {
    modelProfile: string
    reasoningEffort?: string
    permissionMode?: string
    contextWindow?: number
    autoCompact?: boolean
    autoCompactThreshold?: number
  }
}

export interface AnalysisMetadata {
  kind: 'review' | 'diagnosis'
  sourceSessionId: string
  sourceExecutionId?: string
  executionId: string
  evidenceDigest: string
  path?: string
}

export interface ModelOption {
  profile: string
  provider: string
  model: string
  displayName?: string
  contextWindow?: number
  supportsInputImages?: boolean
}

export interface TaskState {
  goalId?: string
  goalRevision?: number
  automaticGoal?: boolean
  status: string
  contextWindow?: number
  executionId?: string
  taskId?: string
  goal?: string
  modelProfile?: string
  provider?: string
  model?: string
  reasoningEffort?: string
}

export interface RuntimeState {
  goal?: Goal | null
  task: TaskState
  queue: Array<{ queueId: string; executionId: string; position: number; status: string }>
}

export interface ModelFailure {
  category: string
  status_code?: number
  code?: string
  attempts: number
  retry_not_before?: string
  stream_started?: boolean
}

export interface UserQuestionDraftResponse {
  question_id: string
  selected_option?: number
  notes?: string
  custom_answer?: string
  confirmed?: boolean
}

export interface UserQuestionDraft {
  current_question_id?: string
  responses?: UserQuestionDraftResponse[]
  raw_payload?: unknown
}

export interface Pending {
  kind: string
  approval?: {
    id: string
    agentId?: string
    tool: string
    arguments: unknown
    pathGrant?: { path: string; access: string }
    reason?: string
    requireExplicitConfirmation?: boolean
  }
  userQuestion?: {
    id: string
    executionId: string
    runId: string
    invocationId: string
    callId: string
    questions?: Array<{
      id: string
      question: string
      options?: Array<{ label: string; description: string; recommended?: boolean }>
    }>
    draft?: UserQuestionDraft
    draftPayload?: unknown
  }
  interaction?: { id: string; serverName: string; request: unknown }
  toolRecovery?: { retryAllowed?: boolean; invocationId: string; tool: string; arguments: unknown }
  modelRecovery?: { failure?: ModelFailure }
  blocker?: { id: string; tool: string; reason: string }
}

export interface RuntimeEvent {
  usageUpdate?: { record: UsageRecord; session: UsageTotals; task: UsageTotals; agent: UsageTotals; recentLimit: number }
  kind: string
  cursor?: number
  occurredAt?: string
  status?: string
  executionId?: string
  taskId?: string
  commandId?: string
  commandStatus?: string
  commandExitCode?: number
  extension?: { extension: string; type: string }
  mcpOverride?: {
    server: string
    tools: string[]
    implementation: 'builtin' | 'mcp'
    reason: string
  }
  error?: string
  modelFailure?: ModelFailure
  tool?: { outcome?: string; id?: string; invocationId?: string; agentId?: string; name?: string; arguments?: unknown; failed?: boolean; canceled?: boolean; duration?: number }
  stream?: { streamId?: string; sequence?: number; type?: string; purpose?: string; delta?: string; toolName?: string; requestId?: string; requestAttempt?: number; liveTokensPerSecond?: number }
  agentId?: string
  agentName?: string
  agentRole?: string
  agentTask?: string
  provider?: string
  modelProfile?: string
  model?: string
  usage?: ModelUsage & Partial<UsageTotals>
  usagePurpose?: string
  requestId?: string
  requestAttempt?: number
  requestChanges?: string[]
  contextWindow?: number
  estimatedInputTokens?: number
  requestDurationMs?: number
  timing?: RequestTiming
  speed?: GenerationMetrics
  compaction?: {
    stage?: string
    mode?: string
    reason?: string
    strategy?: string
    beforeTokens?: number
    afterTokens?: number
    threshold?: number
    turns?: number
    error?: string
  }
}

export interface LiveAgentToolStep {
  id: string
  name: string
  status: 'running' | 'completed' | 'failed'
  durationMs?: number
  detail?: string
}

export interface LiveAgentRun {
  id: string
  name: string
  role?: string
  task?: string
  status: 'running' | 'completed' | 'failed' | 'cancelled'
  activity?: string
  currentTool?: string
  toolCount: number
  tools?: LiveAgentToolStep[]
  startedAt: number
  durationMs?: number
  error?: string
  provider?: string
  modelProfile?: string
  model?: string
  contextWindow?: number
  reasoningText?: string
  outputText?: string
}

export interface Activity {
  id: string
  label: string
  detail?: string
  failed?: boolean
}

export interface LiveToolStep {
  outcome?: string
  id: string
  name: string
  status: 'running' | 'completed' | 'failed'
  detail?: string
  durationMs?: number
}

export interface CommandInfo {
  command_text: string
  id: string
  session_id: string
  execution_id: string
  agent_id: string
  invocation_id: string
  task_id?: string
  background?: boolean
  status: string
  started_at: string
  finished_at?: string
  exit_code?: number
}

export interface CommandOutput {
  command: CommandInfo
  output: string
  cursor: number
  next_cursor: number
  end_cursor: number
  truncated?: boolean
  error?: string
}

export interface MCPServerStatus {
  name: string
  transport: string
  endpoint?: string
  command?: string
  enabled: boolean
  connected: boolean
  toolCount: number
  lastError?: string
}

export interface MCPPromptArgument {
  name: string
  description?: string
  required?: boolean
}

export interface MCPPrompt {
  name: string
  title?: string
  description?: string
  arguments?: MCPPromptArgument[]
}

export interface MCPPromptResult {
  description?: string
  input?: unknown
}

export interface MCPResource {
  uri: string
  name: string
  title?: string
  description?: string
  mimeType?: string
  size?: number
}

export interface MCPResourceTemplate {
  uriTemplate: string
  name: string
  title?: string
  description?: string
  mimeType?: string
}

export type HarnessTab = 'files' | 'review' | 'agents' | 'goal' | 'processes' | 'terminal' | 'mcp' | 'context'

export interface ReviewContext {
  reviewSessionId: string
  executionId?: string
  sourceSessionId: string
  sourceExecutionId?: string
  path: string
  materialsDigest: string
  status?: string
  stale?: boolean
  evidenceVerified?: boolean
}

export interface TaskDiagnosisContext {
  diagnosisSessionId: string
  executionId?: string
  sourceSessionId: string
  sourceExecutionId?: string
  evidenceDigest: string
  status?: string
  stale?: boolean
  evidenceVerified?: boolean
}

export interface HistoryAttachment {
  name: string
  image?: string
  text?: string
}

function failedOutcome(kind: string) { return kind === 'failed' || kind === 'cancelled' }

function commandFailed(status: unknown, exit: unknown): boolean {
  return (typeof exit === 'number' && exit !== 0) || status === 'failed' ||
    status === 'cancelled' || status === 'timed_out' || status === 'interrupted'
}

export function toolFailed(event: RuntimeEvent): boolean {
  if (event.tool?.outcome) return failedOutcome(event.tool.outcome)
  return Boolean(event.tool?.failed || event.tool?.canceled || commandFailed(event.commandStatus, event.commandExitCode))
}

export interface ToolCallItem {
  outcome?: string
  callId: string
  exitCode?: number
  name: string
  arguments: string
  output?: string
  failed?: boolean
}

export interface ViewEntry {
  outcome?: { kind: string; commandStatus?: string; exitCode?: number }
  id: string
  executionId?: string
  inputId?: string
  streamId?: string
  invocationId?: string
  callEntryId?: string
  narration?: boolean
  item: unknown
}

export interface AnswerDraft {
  id: string
  taskId: string
  executionId: string
  sequence: number
  text: string
}

export type TimelineEntry =
  | {
      kind: 'message'
      id: string
      executionId?: string
      inputId?: string
      streamId?: string
      narration?: boolean
      role: 'user' | 'assistant'
      text: string
      attachments?: HistoryAttachment[]
    }
  | {
      kind: 'reasoning'
      id: string
      text: string
      durationMs?: number
    }
  | {
      kind: 'tool_round'
      id: string
      calls: ToolCallItem[]
    }

export interface HistoryMessage {
  id: string
  role: 'user' | 'assistant'
  text: string
  attachments?: HistoryAttachment[]
}

export interface OptimisticMessage extends HistoryMessage {
  sessionId: string
  executionId?: string
}

export function objectValue(value: unknown): JsonObject {
  return value && typeof value === 'object' && !Array.isArray(value) ? value as JsonObject : {}
}

export function safeImageURL(value: unknown): string | undefined {
  return typeof value === 'string' && /^data:image\/(png|jpeg);base64,[a-zA-Z0-9+/=]+$/.test(value)
    ? value
    : undefined
}

export function contentText(value: unknown): string {
  if (typeof value === 'string') return value
  if (Array.isArray(value)) {
    return value.map((part) => {
      const item = objectValue(part)
      if (typeof item.text === 'string') return item.text
      if (item.type === 'input_image' || item.type === 'image') return '[image]'
      if (item.type === 'refusal' && typeof item.refusal === 'string') return item.refusal
      return ''
    }).filter(Boolean).join('\n')
  }
  return ''
}

function extractReasoningText(item: JsonObject): string {
  const summary = contentText(item.summary)
  if (summary.trim()) return summary.trim()
  const content = contentText(item.content)
  if (content.trim()) return content.trim()
  if (typeof item.text === 'string' && item.text.trim()) return item.text.trim()
  return ''
}

export function extractProposedPlan(text: string): { before: string; plan: string; after: string } | null {
  if (!text.toLowerCase().includes('proposed_plan')) return null
  const tokens: string[] = []
  const protectedText = text.replace(/```[\s\S]*?```|`[^`\n]+`/g, (match) => {
    const id = tokens.length
    tokens.push(match)
    return `\x00CODE_${id}\x00`
  })
  const openTag = '<proposed_plan>'
  const closeTags = ['</proposed_plan>', '<proposed_plan_end/>']
  const openIndex = protectedText.indexOf(openTag)
  if (openIndex < 0) return null
  const contentStart = openIndex + openTag.length
  if (protectedText.indexOf(openTag, contentStart) >= 0) return null

  let closeIndex = -1
  let closeLen = 0
  for (const tag of closeTags) {
    const idx = protectedText.indexOf(tag, contentStart)
    if (idx >= 0 && (closeIndex < 0 || idx < closeIndex)) {
      closeIndex = idx
      closeLen = tag.length
    }
  }
  if (closeIndex < 0) return null

  const restore = (segment: string) => segment.replace(/\x00CODE_(\d+)\x00/g, (_, idx) => tokens[Number(idx)] ?? '')
  const plan = restore(protectedText.slice(contentStart, closeIndex)).trim()
  if (!plan || /^[.\u2026\s-]+$/.test(plan)) return null
  return {
    before: restore(protectedText.slice(0, openIndex)).trim(),
    plan,
    after: restore(protectedText.slice(closeIndex + closeLen)).trim(),
  }
}

const HOST_INTERNAL_USER_PROMPTS = new Set([
  'Commands are still running. Use command_status until they finish, or explicitly command_stop them before submitting a final answer. A command start receipt is not evidence of success.',
])

function isHostInternalMessage(role: unknown, text: string): boolean {
  if (role !== 'user') return false
  const trimmed = text.trim()
  return trimmed.startsWith('[Lune runtime context]\n') || HOST_INTERNAL_USER_PROMPTS.has(trimmed)
}

export function buildTimeline(history: ViewEntry[]): TimelineEntry[] {
  const entries: TimelineEntry[] = []
  const byCallId = new Map<string, ToolCallItem>()

  for (const entry of history) {
    const item = objectValue(entry.item)
    if (item.type === 'message' && (item.role === 'user' || item.role === 'assistant')) {
      const parts = item.content ?? item.parts
      const attachments: HistoryAttachment[] = []
      const textParts: unknown[] = []
      if (Array.isArray(parts)) {
        for (const rawPart of parts) {
          const part = objectValue(rawPart)
          const match = typeof part.text === 'string' && /^Attachment: ("(?:[^"\\]|\\.)*")(?:\n([\s\S]*))?$/.exec(part.text)
          if (match && item.role === 'user') {
            try {
              attachments.push({ name: JSON.parse(match[1]) as string, text: match[2] })
              continue
            } catch { /* ordinary message */ }
          }
          const image = part.type === 'input_image' ? safeImageURL(part.image_url) : undefined
          if (image) {
            const last = attachments.at(-1)
            if (last && last.text === undefined && !last.image) last.image = image
            else attachments.push({ name: 'Image', image })
          } else {
            textParts.push(rawPart)
          }
        }
      }
      const text = contentText(Array.isArray(parts) ? textParts : parts)
      if ((!text.trim() && !attachments.length) || isHostInternalMessage(item.role, text)) continue
      entries.push({
        kind: 'message',
        id: entry.id,
        executionId: entry.executionId, inputId: entry.inputId, streamId: entry.streamId, narration: entry.narration,
        role: item.role,
        text,
        attachments: attachments.length ? attachments : undefined,
      })
    } else if (item.type === 'reasoning') {
      const text = extractReasoningText(item)
      if (text) entries.push({ kind: 'reasoning', id: entry.id, text })
    } else if ((item.type === 'function_call' || item.type === 'custom_tool_call') && typeof item.call_id === 'string') {
      const args = item.arguments ?? item.input
      const call: ToolCallItem = {
        callId: item.call_id,
        name: String(item.name ?? 'Tool'),
        arguments: typeof args === 'string' ? args : JSON.stringify(args ?? {}, null, 2),
      }
      byCallId.set(entry.id, call)
      const previous = entries.at(-1)
      if (previous?.kind === 'tool_round') {
        previous.calls.push(call)
      } else {
        entries.push({ kind: 'tool_round', id: entry.id, calls: [call] })
      }
    } else if ((item.type === 'function_call_output' || item.type === 'custom_tool_call_output') && typeof item.call_id === 'string') {
      const call = entry.callEntryId && byCallId.get(entry.callEntryId)
      if (call) {
        const text = contentText(item.output) || (typeof item.output === 'string' ? item.output : '[non-text output]')
        call.output = text
        if (entry.outcome) {
          call.outcome = entry.outcome.kind
          call.failed = failedOutcome(entry.outcome.kind)
          call.exitCode = entry.outcome.exitCode
          continue
        }
        if (item.status === 'skipped') call.outcome = 'skipped'
        if (item.is_error === true) call.failed = true
        if (['command', 'command_status', 'command_stop', 'command_input'].includes(call.name)) {
          // History stores a budgeted command page. Keep the original output
          // visible even if the page was clipped before the JSON could be read.
          try {
            const command = objectValue(objectValue(JSON.parse(text)).command)
            if (typeof command.exit_code === 'number') call.exitCode = command.exit_code
            if (commandFailed(command.status, call.exitCode)) call.failed = true
          } catch {
            if (text.startsWith('Error: ')) call.failed = true
          }
        }
      }
    }
  }
  return entries
}

export function timelineMessages(entries: TimelineEntry[]): HistoryMessage[] {
  return entries
    .filter((entry): entry is Extract<TimelineEntry, { kind: 'message' }> => entry.kind === 'message')
    .map(({ id, role, text, attachments }) => ({ id, role, text, attachments }))
}

export interface TimelineProjection {
  raw: ViewEntry[]
  entries: TimelineEntry[]
  messages: HistoryMessage[]
  streams: Set<string>
  completedTools: Set<string>
  inputs: Set<string>
  executions: Set<string>
}

// A result can update a previously rendered call. Rebuild from a visible
// user boundary so hidden messages cannot split a grouped tool round.
export function projectTimeline(raw: ViewEntry[], replaceFrom: number, previous?: TimelineProjection): TimelineProjection {
  if (previous?.raw === raw) return previous
  let entries: TimelineEntry[] = []
  let messages: HistoryMessage[] = []
  let start = 0
  if (previous && replaceFrom > 0) {
    for (let i = replaceFrom - 1; i >= 0; i--) {
      const item = objectValue(raw[i].item)
      if (item.type !== 'message' || item.role !== 'user') continue
      const id = raw[i].id
      const index = previous.entries.findIndex(e => e.id === id)
      if (index < 0) continue
      start = i + 1
      entries = previous.entries.slice(0, index + 1)
      messages = previous.messages.slice(0, previous.messages.findIndex(m => m.id === id) + 1)
      break
    }
  }
  const tail = buildTimeline(start ? raw.slice(start) : raw)
  const streams = new Set<string>()
  const completedTools = new Set<string>()
  const inputs = new Set<string>()
  const executions = new Set<string>()
  for (const e of raw) {
    if (e.streamId) streams.add(e.streamId)
    if (e.callEntryId && e.invocationId) completedTools.add(e.invocationId)
    if (e.inputId) inputs.add(e.inputId)
    if (e.executionId) executions.add(e.executionId)
  }
  return { raw, entries: entries.concat(tail), messages: messages.concat(timelineMessages(tail)), streams, completedTools, inputs, executions }
}
