import { useCallback, useEffect, useRef, useState, type FormEvent, type ReactNode } from 'react'
import {
  Activity, Bot, Check, ChevronFirst, ChevronLeft, ChevronRight, Copy, Cpu, FileSearch, FolderOpen, Maximize2, Minimize2, Pause, Play,
  Plug, RefreshCw, Settings, Square, SquareTerminal, Target, Terminal, Trash2, X,
} from 'lucide-react'
import { useTranslation } from 'react-i18next'
import type { RuntimeClient } from './runtime'
import { WorkspaceFiles, type WorkspaceInfo } from './workspace-files'
import { AgentInspector } from './agent-inspector'
import type { AgentSnapshot } from './agent-state'
import { TerminalPanel } from './terminal-panel'
import { terminalTargetKey, type TerminalTarget } from './terminal-transport'
import {
  bannerError, btnIcon, btnPlain, btnPlainDanger, btnPrimaryCompact, btnSecondary,
  btnSubtleIcon, cn, fieldInput, fieldSelect, fieldTextarea, statusPill, subtleCard,
} from './ui'
import {
  contentText, objectValue,
  type CommandInfo, type CommandOutput, type Goal, type HarnessTab, type MCPPrompt,
  type MCPPromptResult, type MCPResource, type MCPResourceTemplate, type MCPServerStatus,
  type ModelOption, type ReviewContext, type RuntimeState, type SessionSummary, type TaskDiagnosisContext,
} from './harness-types'
import { deriveSessionUsageMetrics, formatTokenCount, formatCachedInput, type LiveContextOverride } from './usage-metrics'

function extractResponseInputText(input: unknown): string {
  if (input === null || input === undefined) return ''
  if (typeof input === 'string') return input
  const obj = objectValue(input)
  if (typeof obj.text === 'string') return obj.text
  const items = Array.isArray(input) ? input : Array.isArray(obj.items) ? obj.items : null
  if (items) {
    const parts = items.map((entry) => {
      if (typeof entry === 'string') return entry
      const item = objectValue(entry)
      if (item.content !== undefined) return contentText(item.content)
      if (typeof item.text === 'string') return item.text
      return contentText([entry])
    }).filter(Boolean)
    if (parts.length > 0) return parts.join('\n\n')
  }
  const direct = contentText(input)
  if (direct) return direct
  try {
    return JSON.stringify(input, null, 2)
  } catch {
    return String(input)
  }
}

function parseTemplateParams(uriTemplate: string): string[] {
  const names: string[] = []
  const seen = new Set<string>()
  const re = /\{[+]?([a-zA-Z0-9_.-]+)\}/g
  let m: RegExpExecArray | null
  while ((m = re.exec(uriTemplate)) !== null) {
    const key = m[1]
    if (!seen.has(key)) {
      seen.add(key)
      names.push(key)
    }
  }
  return names
}

function resolveUriTemplate(uriTemplate: string, values: Record<string, string>): string {
  return uriTemplate.replace(/\{([+]?)([a-zA-Z0-9_.-]+)\}/g, (_, plus: string, key: string) => {
    const raw = values[key] ?? ''
    if (!raw) return `{${plus}${key}}`
    return plus ? raw : encodeURIComponent(raw)
  })
}

export function HarnessPanel({
  streamBlocked,
  client,
  workspace,
  visible,
  fullScreen,
  onToggleFullScreen,
  tab,
  onTabChange,
  onClose,
  capabilities,
  activeSession,
  runtime,
  models,
  initialFile,
  initialCommandId,
  taskChanges,
  onInsertPath,
  onInsertText,
  onOpenMCPSettings,
  onRefreshState,
  onChangeReasoningEffort,
  liveContext,
  terminalTarget,
  permissionMode,
  allowedPermissionModes,
  onChangePermissionMode,
  agents,
  selectedAgentId,
  onSelectAgent,
  onStartReview,
  onApplyAnalysis,
  onReturnFromAnalysis,
  reviewContext,
  onCheckReviewFreshness,
  onStartDiagnosis,
  diagnosisContext,
  onCheckDiagnosisFreshness,
}: {
  client: RuntimeClient
  streamBlocked: boolean
  workspace: WorkspaceInfo | null
  visible: boolean
  fullScreen: boolean
  onToggleFullScreen: () => void
  tab: HarnessTab
  onTabChange: (tab: HarnessTab) => void
  onClose: () => void
  capabilities: string[]
  activeSession: SessionSummary | null
  runtime: RuntimeState
  models: ModelOption[]
  initialFile?: string
  initialCommandId?: string
  taskChanges?: ReactNode
  onInsertPath: (path: string) => void
  onInsertText?: (text: string) => void
  onOpenMCPSettings?: () => void
  onRefreshState: () => Promise<void>
  onChangeReasoningEffort?: (effort: string) => void
  liveContext?: LiveContextOverride
  terminalTarget?: TerminalTarget | null
  permissionMode?: string
  allowedPermissionModes?: string[]
  onChangePermissionMode?: (mode: string) => void
  agents?: AgentSnapshot[]
  selectedAgentId?: string
  onSelectAgent?: (id: string) => void
  onStartReview?: (path: string) => Promise<void>
  onApplyAnalysis?: () => Promise<void>
  onReturnFromAnalysis?: () => Promise<void>
  reviewContext?: ReviewContext
  onCheckReviewFreshness?: () => Promise<boolean>
  onStartDiagnosis?: () => Promise<void>
  diagnosisContext?: TaskDiagnosisContext
  onCheckDiagnosisFreshness?: () => Promise<boolean>
}) {
  const { t } = useTranslation()
  const has = (cap: string) => capabilities.includes(cap)
  const subagents = (agents ?? []).filter((a) => !a.isLead)
  const runningSubagents = subagents.filter((a) => a.status === 'running').length
  const agentsBadge = runningSubagents > 0 ? String(runningSubagents) : subagents.length > 0 ? String(subagents.length) : ''
  const tabs: Array<{ id: HarnessTab; label: string; icon: typeof FolderOpen; available: boolean; badge?: string }> = [
    { id: 'files', label: 'Files', icon: FolderOpen, available: has('workspace.files') },
    { id: 'review', label: 'Review', icon: FileSearch, available: (has('review.workspace') || has('task.diagnose')) && Boolean(activeSession) },
    { id: 'agents', label: 'Agents', icon: Bot, available: true, badge: agentsBadge || undefined },
    { id: 'goal', label: 'Goal', icon: Target, available: has('goal.manage') && Boolean(activeSession) },
    { id: 'processes', label: 'Processes', icon: Terminal, available: has('command.control') && Boolean(activeSession) },
    { id: 'terminal', label: 'Terminal', icon: SquareTerminal, available: Boolean(terminalTarget) },
    { id: 'mcp', label: 'MCP', icon: Plug, available: has('mcp.inspect') },
    { id: 'context', label: 'Context', icon: Activity, available: true },
  ]
  const visibleTabs = tabs.filter((item) => item.available)
  const effectiveTab = visibleTabs.some((item) => item.id === tab) ? tab : (visibleTabs[0]?.id ?? 'context')
  const tabsRef = useRef<HTMLDivElement | null>(null)
  const [tabFade, setTabFade] = useState({ left: false, right: false })
  const targetKey = terminalTargetKey(terminalTarget)
  const [mountedTargets, setMountedTargets] = useState<Array<{ key: string; target: TerminalTarget }>>([])
  const terminalMounted = mountedTargets.length > 0

  useEffect(() => {
    if (!visible || effectiveTab !== 'terminal' || !terminalTarget || !targetKey) return
    setMountedTargets((prev) => {
      const existing = prev.find((item) => item.key === targetKey)
      if (existing && existing.target === terminalTarget) return prev
      const filtered = prev.filter((item) => item.key !== targetKey)
      const next = [...filtered, { key: targetKey, target: terminalTarget }]
      return next.length > 6 ? next.slice(next.length - 6) : next
    })
  }, [visible, effectiveTab, terminalTarget, targetKey])

  useEffect(() => {
    if (!visible) return
    const el = tabsRef.current
    if (!el) return

    const syncFade = () => {
      const left = el.scrollLeft > 2
      const right = el.scrollLeft + el.clientWidth < el.scrollWidth - 2
      setTabFade((prev) => (prev.left === left && prev.right === right ? prev : { left, right }))
    }

    let targetLeft: number | null = null
    let rafId: number | null = null
    let lastTs = 0

    const cancelAnim = () => {
      if (rafId !== null) {
        window.cancelAnimationFrame(rafId)
        rafId = null
      }
      lastTs = 0
      targetLeft = null
    }

    const step = (ts: number) => {
      rafId = null
      if (targetLeft === null) {
        lastTs = 0
        return
      }
      const gap = targetLeft - el.scrollLeft
      if (Math.abs(gap) <= 0.5) {
        el.scrollLeft = targetLeft
        targetLeft = null
        lastTs = 0
        syncFade()
        return
      }
      const dt = lastTs ? Math.min(0.05, Math.max(0.001, (ts - lastTs) / 1000)) : 1 / 120
      lastTs = ts
      const alpha = 1 - Math.exp(-20 * dt)
      const delta = Math.abs(gap) * alpha
      el.scrollLeft += Math.sign(gap) * Math.max(0.5, delta)
      syncFade()
      rafId = window.requestAnimationFrame(step)
    }

    const onWheel = (e: WheelEvent) => {
      if (el.scrollWidth <= el.clientWidth + 1) return
      if (Math.abs(e.deltaY) <= Math.abs(e.deltaX)) return
      e.preventDefault()
      const scale = e.deltaMode === 1 ? 16 : e.deltaMode === 2 ? el.clientWidth : 1
      const delta = e.deltaY * scale
      const maxScroll = Math.max(0, el.scrollWidth - el.clientWidth)
      const base = targetLeft ?? el.scrollLeft
      const nextTarget = Math.max(0, Math.min(maxScroll, base + delta))
      if (window.matchMedia?.('(prefers-reduced-motion: reduce)').matches) {
        cancelAnim()
        el.scrollLeft = nextTarget
        syncFade()
        return
      }
      targetLeft = nextTarget
      if (rafId === null) {
        lastTs = 0
        rafId = window.requestAnimationFrame(step)
      }
    }

    const onScroll = () => {
      if (rafId === null) targetLeft = null
      syncFade()
    }

    el.addEventListener('wheel', onWheel, { passive: false })
    el.addEventListener('scroll', onScroll, { passive: true })

    let observer: ResizeObserver | null = null
    if (typeof ResizeObserver !== 'undefined') {
      observer = new ResizeObserver(syncFade)
      observer.observe(el)
    }
    syncFade()

    return () => {
      el.removeEventListener('wheel', onWheel)
      el.removeEventListener('scroll', onScroll)
      observer?.disconnect()
      cancelAnim()
    }
  }, [visible, visibleTabs.length])

  useEffect(() => {
    if (!visible) return
    const activeBtn = tabsRef.current?.querySelector<HTMLButtonElement>('button.active')
    activeBtn?.scrollIntoView({ inline: 'nearest', block: 'nearest', behavior: 'smooth' })
  }, [visible, effectiveTab])

  if (!visible && !terminalMounted) return null

  return (
    <aside
      className={cn(
        'harness-panel z-[5] h-full min-h-0 min-w-0 flex-col border-l-[0.5px] border-line-subtle bg-sidebar',
        visible ? 'flex' : 'hidden',
        visible && fullScreen && 'fullscreen fixed inset-0 z-[60] h-dvh w-screen border-0',
      )}
      aria-label={t('Harness')}
      aria-hidden={!visible || undefined}
      onKeyDown={(event) => {
        if (event.key !== 'Escape') return
        if (event.target instanceof Element && event.target.closest('.terminal-panel')) return
        onClose()
      }}
    >
      <header className="harness-panel-header flex h-[52px] items-center justify-between gap-1.5 border-b-[0.5px] border-line-subtle bg-[var(--bg-glass)] backdrop-blur-[40px] px-2.5">
        <div
          ref={tabsRef}
          className={cn(
            'harness-tabs flex min-w-0 flex-1 items-center gap-0.5 overflow-x-auto',
            tabFade.left && 'can-scroll-left',
            tabFade.right && 'can-scroll-right',
          )}
          role="tablist"
        >
          {visibleTabs.map((item) => {
            const Icon = item.icon
            const active = effectiveTab === item.id
            return (
              <button
                key={item.id}
                type="button"
                role="tab"
                aria-selected={active}
                className={cn(
                  'inline-flex h-8 flex-none cursor-pointer items-center gap-1.5 whitespace-nowrap rounded-[8px] border-0 px-2.5 text-[12.5px] font-medium transition-[background,color] duration-120',
                  active ? 'active bg-hover text-focal' : 'bg-transparent text-ink-secondary hover:bg-hover hover:text-ink',
                )}
                onClick={() => onTabChange(item.id)}
              >
                <Icon size={14} aria-hidden="true" />
                <span>{t(item.label)}</span>
                {item.badge && (
                  <span className="rounded-full bg-muted px-1.5 py-[1px] font-mono text-[10px] leading-tight text-ink-secondary">
                    {item.badge}
                  </span>
                )}
              </button>
            )
          })}
        </div>
        <button type="button" className={cn('icon-button', btnIcon)} aria-label={t(fullScreen ? 'Exit full screen' : 'Expand panel')} title={t(fullScreen ? 'Exit full screen' : 'Expand panel')} onClick={onToggleFullScreen}>
          {fullScreen ? <Minimize2 size={15} /> : <Maximize2 size={15} />}
        </button>
        <button type="button" className={cn('icon-button', btnIcon)} aria-label={t('Close')} title={t('Close')} onClick={onClose}>
          <X size={16} />
        </button>
      </header>

      <div className="harness-panel-body flex min-h-0 flex-1 flex-col overflow-hidden">
        {visible && effectiveTab === 'files' && has('workspace.files') && (
          <WorkspaceFiles
            client={client}
            workspace={workspace}
            visible={visible}
            close={onClose}
            initialFile={initialFile}
            onInsertPath={onInsertPath}
            embedded
          />
        )}
        {visible && effectiveTab === 'review' && (has('review.workspace') || has('task.diagnose')) && activeSession && (
          <WorkspaceReviewPanel
            streamBlocked={streamBlocked}
            activeSession={activeSession}
            reviewContext={reviewContext}
            canReview={has('review.workspace')}
            canDiagnose={has('task.diagnose')}
            taskStatus={runtime.task.status}
            onStartReview={onStartReview ?? (async () => undefined)}
            onApply={has('analysis.apply') ? onApplyAnalysis : undefined}
            onReturn={onReturnFromAnalysis}
            reviewComplete={reviewContext?.status === 'completed'}
            diagnosisComplete={diagnosisContext?.status === 'completed'}
            onCheckFreshness={onCheckReviewFreshness ?? (async () => false)}
            onStartDiagnosis={onStartDiagnosis ?? (async () => undefined)}
            diagnosisContext={diagnosisContext}
            onCheckDiagnosisFreshness={onCheckDiagnosisFreshness ?? (async () => false)}
          />
        )}
        {visible && effectiveTab === 'agents' && (
          <AgentInspector
            agents={agents ?? []}
            selectedAgentId={selectedAgentId ?? ''}
            onSelectAgent={onSelectAgent ?? (() => undefined)}
          />
        )}
        {visible && effectiveTab === 'goal' && activeSession && (
          <GoalInspector
            streamBlocked={streamBlocked}
            client={client}
            sessionId={activeSession.id}
            goal={runtime.goal ?? null}
            sessionPaused={runtime.task.status === 'paused'}
            sessionBusy={runtime.task.status === 'running' || runtime.task.status === 'queued' || runtime.task.status === 'paused' || runtime.queue.length > 0}
            onUpdated={onRefreshState}
          />
        )}
        {visible && effectiveTab === 'processes' && activeSession && (
          <ProcessInspector
            key={JSON.stringify([activeSession.id, initialCommandId])}
            client={client}
            sessionId={activeSession.id}
            initialCommandId={initialCommandId}
            visible={visible && effectiveTab === 'processes'}
          />
        )}
        {mountedTargets.map((item) => {
          const isCurrent = visible && effectiveTab === 'terminal' && item.key === targetKey
          return (
            <div key={item.key} className={cn('min-h-0 flex-1 flex-col overflow-hidden', isCurrent ? 'flex' : 'hidden')}>
              <TerminalPanel key={item.key} target={item.target} visible={isCurrent} />
            </div>
          )
        })}
        {visible && effectiveTab === 'mcp' && (
          <MCPInspector
            client={client}
            sessionId={activeSession?.id ?? ''}
            onInsertText={onInsertText}
            onOpenMCPSettings={onOpenMCPSettings}
          />
        )}
        {visible && effectiveTab === 'context' && (
          <ContextInspector
            taskChanges={taskChanges}
            activeSession={activeSession}
            runtime={runtime}
            models={models}
            capabilities={capabilities}
            onChangeReasoningEffort={onChangeReasoningEffort}
            liveContext={liveContext}
            permissionMode={permissionMode}
            allowedPermissionModes={allowedPermissionModes}
            onChangePermissionMode={onChangePermissionMode}
          />
        )}
      </div>
    </aside>
  )
}

function WorkspaceReviewPanel({
  streamBlocked,
  activeSession,
  reviewContext,
  canReview,
  canDiagnose,
  taskStatus,
  onStartReview,
  onApply,
  onReturn,
  reviewComplete,
  diagnosisComplete,
  onCheckFreshness,
  onStartDiagnosis,
  diagnosisContext,
  onCheckDiagnosisFreshness,
}: {
  streamBlocked: boolean
  activeSession: SessionSummary
  reviewContext?: ReviewContext
  canReview: boolean
  canDiagnose: boolean
  taskStatus: string
  onStartReview: (path: string) => Promise<void>
  onApply?: () => Promise<void>
  onReturn?: () => Promise<void>
  reviewComplete: boolean
  diagnosisComplete: boolean
  onCheckFreshness: () => Promise<boolean>
  onStartDiagnosis: () => Promise<void>
  diagnosisContext?: TaskDiagnosisContext
  onCheckDiagnosisFreshness: () => Promise<boolean>
}) {
  const { t } = useTranslation()
  const [path, setPath] = useState('')
  const [starting, setStarting] = useState(false)
  const [diagnosing, setDiagnosing] = useState(false)
  const [checking, setChecking] = useState(false)
  const [applying, setApplying] = useState(false)
  const [checkingDiagnosis, setCheckingDiagnosis] = useState(false)
  const [stale, setStale] = useState<boolean | undefined>(reviewContext?.stale)
  const [diagnosisStale, setDiagnosisStale] = useState<boolean | undefined>(diagnosisContext?.stale)
  const [error, setError] = useState('')

  useEffect(() => setStale(reviewContext?.stale), [reviewContext?.reviewSessionId, reviewContext?.stale])
  useEffect(() => setDiagnosisStale(diagnosisContext?.stale), [diagnosisContext?.diagnosisSessionId, diagnosisContext?.stale])

  const start = async () => {
    if (starting) return
    setStarting(true)
    setError('')
    try {
      await onStartReview(path.trim())
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : String(cause))
    } finally {
      setStarting(false)
    }
  }

  const checkFreshness = async () => {
    if (checking) return
    setChecking(true)
    setError('')
    try {
      setStale(await onCheckFreshness())
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : String(cause))
    } finally {
      setChecking(false)
    }
  }

  const applyFindings = async () => {
    if (applying) return
    setApplying(true)
    setError('')
    try {
      await onApply?.()
    } catch (cause) {
      setError(cause instanceof Error ? cause.message : String(cause))
    } finally {
      setApplying(false)
    }
  }

  const startDiagnosis = async () => {
    if (diagnosing) return
    setDiagnosing(true)
    setError('')
    try { await onStartDiagnosis() }
    catch (cause) { setError(cause instanceof Error ? cause.message : String(cause)) }
    finally { setDiagnosing(false) }
  }

  const checkDiagnosisFreshness = async () => {
    if (checkingDiagnosis) return
    setCheckingDiagnosis(true)
    setError('')
    try { setDiagnosisStale(await onCheckDiagnosisFreshness()) }
    catch (cause) { setError(cause instanceof Error ? cause.message : String(cause)) }
    finally { setCheckingDiagnosis(false) }
  }

  return (
    <section className="flex min-h-0 flex-1 flex-col gap-4 overflow-auto p-4" aria-busy={starting}>
      {activeSession.analysis?.sourceSessionId && onReturn && (
        <button type="button" className={btnPlain} onClick={() => void onReturn()}>{t('Return to source without running')}</button>
      )}
      {canReview && <>
        <div>
          <h3 className="m-0 text-[14px] font-semibold text-ink">{t('Review workspace changes')}</h3>
          <p className="mb-0 mt-1.5 text-[12.5px] leading-[1.55] text-ink-secondary">
            {t('A separate read-only model session reviews staged, unstaged, and untracked text changes, then reports findings with evidence.')}
          </p>
        </div>
        <label className="grid gap-1.5 text-[12.5px] font-medium text-ink">
          {t('Path (optional)')}
          <input className={fieldInput} value={path} onChange={(event) => setPath(event.target.value)} placeholder="src/" disabled={starting} />
        </label>
        <div className="text-[12px] leading-[1.5] text-ink-muted">
          {t('The review runs in its own conversation and does not interrupt the source session.')}
        </div>
      </>}
      {reviewContext && (
        <>
          <div className="flex flex-wrap items-center justify-between gap-2 rounded-[9px] border border-line-subtle bg-subtle px-2.5 py-2 text-[12px]">
            <span className="text-ink-secondary">
              {stale === undefined
                ? t('Review evidence freshness has not been checked.')
                : stale
                  ? reviewContext.evidenceVerified === false
                    ? t('This review’s evidence link cannot be verified. Run a fresh review before using its findings.')
                    : t('Workspace evidence changed after this review started.')
                  : t('Workspace evidence still matches this review.')}
            </span>
            <button type="button" className={btnPlain} disabled={checking} onClick={() => void checkFreshness()}>
              {checking ? t('Checking…') : t('Check freshness')}
            </button>
          </div>
          <div>
            <button type="button" className={btnSecondary} disabled={!onApply || streamBlocked || !reviewContext.sourceSessionId || applying || !reviewComplete || stale === true} onClick={() => void applyFindings()}>
              {applying ? t('Sending findings…') : t('Ask source session to address findings')}
            </button>
            {!reviewComplete && <p className="mb-0 mt-1.5 text-[11.5px] text-ink-muted">{t('Wait for the review to finish before sending its findings.')}</p>}
          </div>
        </>
      )}
      {canDiagnose && (
        <div className="mt-1 grid gap-2 border-t border-line-subtle pt-4">
          <div>
            <h3 className="m-0 text-[14px] font-semibold text-ink">{t('Diagnose task')}</h3>
            <p className="mb-0 mt-1.5 text-[12.5px] leading-[1.55] text-ink-secondary">
              {t('Analyze task state, pending requests, recent events, command output, and conversation in a separate read-only session.')}
            </p>
          </div>
          <div className="text-[12px] text-ink-muted">{t('Current task state')}: {t(taskStatus)}</div>
          <div>
            <button type="button" className={btnSecondary} disabled={streamBlocked || diagnosing} onClick={() => void startDiagnosis()}>
              {diagnosing ? t('Starting diagnosis…') : t('Analyze task state')}
            </button>
          </div>
        </div>
      )}
      {diagnosisContext && (
        <div className="grid gap-2 rounded-[9px] border border-line-subtle bg-subtle px-2.5 py-2 text-[12px]">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <span className="text-ink-secondary">
              {diagnosisStale === undefined
                ? t('Diagnosis evidence freshness has not been checked.')
                : diagnosisStale
                  ? diagnosisContext.evidenceVerified === false
                    ? t('This diagnosis’s evidence link cannot be verified. Run a fresh diagnosis before using its next steps.')
                    : t('Task evidence changed after this diagnosis started.')
                  : t('Task evidence still matches this diagnosis.')}
            </span>
            <button type="button" className={btnPlain} disabled={checkingDiagnosis} onClick={() => void checkDiagnosisFreshness()}>
              {checkingDiagnosis ? t('Checking…') : t('Check freshness')}
            </button>
          </div>
          <div>
            <button type="button" className={btnSecondary} disabled={!onApply || streamBlocked || applying || !diagnosisComplete || diagnosisStale === true} onClick={() => void applyFindings()}>
              {applying ? t('Sending next steps…') : t('Send next steps to source session')}
            </button>
          </div>
        </div>
      )}
      {error && <div className={bannerError} role="alert">{error}</div>}
      {canReview && <div>
        <button type="button" className={btnPrimaryCompact} disabled={streamBlocked || starting || !activeSession.id} onClick={() => void start()}>
          <FileSearch size={15} aria-hidden="true" />
          {starting ? t('Starting review…') : t('Review changes')}
        </button>
      </div>}
    </section>
  )
}

function GoalInspector({
  streamBlocked,
  client,
  sessionId,
  goal,
  sessionBusy,
  sessionPaused,
  onUpdated,
}: {
  client: RuntimeClient
  sessionId: string
  goal: Goal | null
  streamBlocked: boolean
  sessionBusy: boolean
  sessionPaused: boolean
  onUpdated: () => Promise<void>
}) {
  const { t } = useTranslation()
  const [objective, setObjective] = useState('')
  const [budget, setBudget] = useState('')
  const [editing, setEditing] = useState(false)
  const [working, setWorking] = useState(false)
  const busy = streamBlocked || working
  const [error, setError] = useState('')

  const run = async (work?: () => Promise<void>) => {
    if (streamBlocked) return
    setWorking(true)
    setError('')
    try {
      await work?.()
      await onUpdated()
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err))
    } finally {
      setWorking(false)
    }
  }

  const createGoal = (event: FormEvent) => {
    event.preventDefault()
    const trimmed = objective.trim()
    if (!trimmed) return
    const parsedBudget = budget.trim() ? Number(budget.trim()) : undefined
    if (parsedBudget !== undefined && (!Number.isSafeInteger(parsedBudget) || parsedBudget <= 0)) {
      setError(t('Token budget must be a positive integer.'))
      return
    }
    void run(async () => {
      await client.request('goal.create', {
        sessionId,
        objective: trimmed,
        ...(parsedBudget !== undefined ? { tokenBudget: parsedBudget } : {}),
      })
      setObjective('')
      setBudget('')
    })
  }

  const saveEdit = (event: FormEvent) => {
    event.preventDefault()
    const trimmed = objective.trim()
    const parsedBudget = budget.trim() ? Number(budget.trim()) : null
    if (parsedBudget !== null && (!Number.isSafeInteger(parsedBudget) || parsedBudget <= 0)) {
      setError(t('Token budget must be a positive integer.'))
      return
    }
    void run(async () => {
      if (trimmed && trimmed !== goal?.objective) {
        await client.request('goal.edit', { sessionId, objective: trimmed })
      }
      await client.request('goal.setBudget', { sessionId, tokenBudget: parsedBudget })
      setEditing(false)
    })
  }

  const fieldCls = 'flex flex-col gap-1.5 text-[12.5px] font-medium text-ink-secondary'

  return (
    <div className="inspector-pane flex min-h-0 flex-1 flex-col gap-3.5 overflow-y-auto p-4">
      <div className="inspector-head flex items-center justify-between">
        <h3 className="m-0 text-[14px] font-semibold text-ink">{t('Persistent goal')}</h3>
        <button type="button" className={btnSubtleIcon} aria-label={t('Refresh')} disabled={busy} onClick={() => void run()}>
          <RefreshCw size={13} className={busy ? 'spin' : undefined} />
        </button>
      </div>
      {error && <div className={cn('form-error', bannerError)} role="alert">{error}</div>}

      {!goal || goal.status === 'complete' ? (
        <form className="inspector-form flex flex-col gap-3" onSubmit={createGoal}>
          <p className="inspector-hint m-0 text-[13px] leading-[1.55] text-ink-muted">{t('Create a persistent objective that guides autonomous execution across turns.')}</p>
          <label className={fieldCls}>
            {t('Objective')}
            <textarea
              rows={4}
              className={cn(fieldTextarea, 'resize-y')}
              value={objective}
              disabled={busy || sessionBusy}
              onChange={(event) => setObjective(event.target.value)}
              placeholder={t('Describe the goal to pursue…')}
              required
            />
          </label>
          <label className={fieldCls}>
            {t('Token budget (optional)')}
            <input
              type="number"
              min={1}
              className={fieldInput}
              value={budget}
              disabled={busy || sessionBusy}
              onChange={(event) => setBudget(event.target.value)}
              placeholder="e.g. 120000"
            />
          </label>
          <button className={btnPrimaryCompact} disabled={busy || sessionBusy || !objective.trim()}>
            <Target size={14} aria-hidden="true" />
            <span>{t('Start goal')}</span>
          </button>
        </form>
      ) : (
        <div className={cn('goal-card flex flex-col gap-3 rounded-[11px] border border-line bg-canvas p-3.5')}>
          <div className="goal-status-row flex items-center justify-between">
            <span className={cn(statusPill, goal.status === 'active' && 'border-accent bg-accent text-accent-fg')}>{t(goal.status)}</span>
            <span className="goal-rev font-mono text-[11.5px] text-ink-muted">rev {goal.revision}</span>
          </div>
          {!editing ? (
            <>
              <p className="goal-objective m-0 text-[13.5px] leading-[1.55] text-ink">{goal.objective}</p>
              <div className="goal-metrics grid grid-cols-2 gap-2">
                <div className="rounded-[8px] bg-subtle px-2.5 py-2">
                  <span className="block text-[11px] text-ink-muted">{t('Tokens used')}</span>
                  <strong className="mt-0.5 block font-mono text-[12.5px] font-semibold text-ink">{goal.tokens_used.toLocaleString()}{goal.token_budget ? ` / ${goal.token_budget.toLocaleString()}` : ''}</strong>
                </div>
                <div className="rounded-[8px] bg-subtle px-2.5 py-2">
                  <span className="block text-[11px] text-ink-muted">{t('Cached')}</span>
                  <strong className="mt-0.5 block font-mono text-[12.5px] font-semibold text-ink">{goal.cached_tokens.toLocaleString()}</strong>
                </div>
              </div>
              {goal.token_budget && goal.token_budget > 0 && (
                <div className="meter-track h-1.5 w-full overflow-hidden rounded-full bg-muted" aria-hidden="true">
                  <div className="meter-fill h-full rounded-full bg-ink transition-[width] duration-200" style={{ width: `${Math.min(100, Math.round((goal.tokens_used / goal.token_budget) * 100))}%` }} />
                </div>
              )}
              {goal.stop_reason && <p className="inspector-hint m-0 text-[13px] leading-[1.55] text-ink-muted">{goal.stop_reason}</p>}
              <div className="goal-actions flex flex-wrap items-center gap-2 pt-1">
                {goal.status === 'active' ? (
                  <button type="button" className={btnSecondary} disabled={busy} onClick={() => void run(async () => { await client.request('goal.pause', { sessionId }) })}>
                    <Pause size={13} aria-hidden="true" />
                    <span>{t('Pause')}</span>
                  </button>
                ) : (
                  <button type="button" className={btnPrimaryCompact} disabled={busy || (sessionBusy && !sessionPaused)} onClick={() => void run(async () => { await client.request('goal.resume', { sessionId }) })}>
                    <Play size={13} aria-hidden="true" />
                    <span>{t('Resume')}</span>
                  </button>
                )}
                <button
                  type="button"
                  className={btnSecondary}
                  disabled={busy || sessionBusy}
                  onClick={() => {
                    setObjective(goal.objective)
                    setBudget(goal.token_budget ? String(goal.token_budget) : '')
                    setEditing(true)
                  }}
                >
                  <span>{t('Edit')}</span>
                </button>
                <button
                  type="button"
                  className={btnPlainDanger}
                  disabled={busy || sessionBusy}
                  onClick={() => void run(async () => { await client.request('goal.clear', { sessionId }) })}
                >
                  <Trash2 size={13} aria-hidden="true" />
                  <span>{t('Clear')}</span>
                </button>
              </div>
            </>
          ) : (
            <form className="inspector-form flex flex-col gap-3" onSubmit={saveEdit}>
              <label className={fieldCls}>
                {t('Objective')}
                <textarea rows={3} className={cn(fieldTextarea, 'resize-y')} value={objective} disabled={busy} onChange={(event) => setObjective(event.target.value)} required />
              </label>
              <label className={fieldCls}>
                {t('Token budget (optional)')}
                <input type="number" min={1} className={fieldInput} value={budget} disabled={busy} onChange={(event) => setBudget(event.target.value)} />
              </label>
              <div className="goal-actions flex items-center justify-end gap-2">
                <button type="button" className={btnPlain} disabled={busy} onClick={() => setEditing(false)}>{t('Cancel')}</button>
                <button className={btnPrimaryCompact} disabled={busy}>{t('Save')}</button>
              </div>
            </form>
          )}
        </div>
      )}
    </div>
  )
}

function activeCommand(cmd: CommandInfo) {
  return cmd.status === 'running' || cmd.status === 'stopping'
}

// The list and the selected log are independent snapshots. Once the server
// reports a stop or an exit, a late running snapshot cannot undo it.
function mergeCommand(previous: CommandInfo | undefined, next: CommandInfo) {
  if (previous && (!activeCommand(previous) || (previous.status === 'stopping' && next.status === 'running'))) {
    return previous
  }
  return next
}

function updateCommand(commands: CommandInfo[], cmd: CommandInfo) {
  const index = commands.findIndex(item => item.id === cmd.id)
  if (index < 0) return [cmd, ...commands]
  const next = commands.slice()
  next[index] = mergeCommand(commands[index], cmd)
  return next
}

function ProcessInspector({
  client,
  sessionId,
  initialCommandId,
  visible,
}: {
  client: RuntimeClient
  sessionId: string
  initialCommandId?: string
  visible: boolean
}) {
  const { t } = useTranslation()
  const [commands, setCommands] = useState<CommandInfo[]>([])
  const [selectedId, setSelectedId] = useState(initialCommandId ?? '')
  const [output, setOutput] = useState<Omit<CommandOutput, 'command'> | null>(null)
  // Empty follows the tail. Retain requested byte offsets for exact back
  // navigation, including pages that cross a retention gap.
  const [pages, setPages] = useState<number[]>([])
  const [refresh, setRefresh] = useState(0)
  const [busy, setBusy] = useState(false)
  const [listError, setListError] = useState('')
  const [readError, setReadError] = useState('')
  const [stopError, setStopError] = useState('')
  const error = stopError || readError || listError
  const logRef = useRef<HTMLPreElement | null>(null)
  const lastStart = useRef<number | undefined>(undefined)
  const cursor = pages.at(-1)
  const followLog = cursor === undefined

  const select = (id: string) => {
    if (id !== selectedId) setOutput(null)
    setSelectedId(id)
    setPages([])
    setStopError('')
    setReadError('')
  }

  useEffect(() => {
    let cancelled = false
    let timer: number | undefined
    const load = async () => {
      try {
        const list = await client.request<CommandInfo[]>('command.list', { sessionId })
        if (cancelled) return
        setListError('')
        setCommands(previous => {
          const byId = new Map(previous.map(cmd => [cmd.id, cmd]))
          const merged = (list ?? []).map(cmd => {
            const current = byId.get(cmd.id)
            byId.delete(cmd.id)
            return mergeCommand(current, cmd)
          })
          // A log can arrive before an older list that predates its command.
          return [...byId.values(), ...merged]
        })
        if (visible && list?.some(activeCommand)) {
          timer = window.setTimeout(() => void load(), 1500)
        }
      } catch (err) {
        if (cancelled) return
        setListError(err instanceof Error ? err.message : String(err))
        if (visible) timer = window.setTimeout(() => void load(), 3000)
      }
    }
    void load()
    return () => {
      cancelled = true
      window.clearTimeout(timer)
    }
  }, [client, sessionId, refresh, visible])

  // Each selection owns its read and poll timer. Changing the page cancels
  // publication of late responses without disturbing the process list.
  useEffect(() => {
    if (!selectedId || !visible) return
    let cancelled = false
    let timer: number | undefined
    const load = async () => {
      try {
        const page = await client.request<CommandOutput>('command.read', {
          sessionId, commandId: selectedId, ...(followLog ? { tail: true } : { cursor }), waitMs: 0,
        })
        if (cancelled) return
        if (page.command.id !== selectedId || page.command.session_id !== sessionId) return
        setReadError('')
        const { command, ...body } = page
        setCommands(previous => updateCommand(previous, command))
        setOutput(body)
        if (followLog && activeCommand(command)) {
          timer = window.setTimeout(() => void load(), 1500)
        }
      } catch (err) {
        if (cancelled) return
        setReadError(err instanceof Error ? err.message : String(err))
        timer = window.setTimeout(() => void load(), 3000)
      }
    }
    void load()
    return () => {
      cancelled = true
      window.clearTimeout(timer)
    }
  }, [client, sessionId, selectedId, cursor, followLog, refresh, visible])

  const selected = commands.find(cmd => cmd.id === selectedId)
  const selectedActive = selected && activeCommand(selected)
  const reload = () => {
    setStopError('')
    setRefresh(n => n + 1)
  }

  useEffect(() => {
    if (!logRef.current || !output) return
    if (followLog) logRef.current.scrollTop = logRef.current.scrollHeight
    else if (lastStart.current !== output.cursor) logRef.current.scrollTop = 0
    lastStart.current = output.cursor
  }, [output, followLog])

  const handleLogScroll = () => {
    const el = logRef.current
    if (!el || !output || !followLog || output.screen) return
    if (el.scrollHeight - el.scrollTop - el.clientHeight > 24) setPages([output.cursor])
  }

  const stopCommand = async (commandId: string) => {
    setBusy(true)
    setStopError('')
    try {
      const { command } = await client.request<CommandOutput>('command.stop', { sessionId, commandId })
      if (command.id === commandId && command.session_id === sessionId) {
        setCommands(previous => updateCommand(previous, command))
      }
      setRefresh(n => n + 1)
    } catch (err) {
      setStopError(err instanceof Error ? err.message : String(err))
    } finally {
      setBusy(false)
    }
  }

  return (
    <div className="inspector-pane flex min-h-0 flex-1 flex-col gap-3.5 overflow-y-auto p-4">
      <div className="inspector-head flex items-center justify-between">
        <h3 className="m-0 text-[14px] font-semibold text-ink">{t('Commands & processes')}</h3>
        <button type="button" className={btnSubtleIcon} aria-label={t('Refresh')} disabled={busy} onClick={reload}>
          <RefreshCw size={13} className={busy ? 'spin' : undefined} />
        </button>
      </div>
      {error && <div className={cn('form-error', bannerError)} role="alert">{error}</div>}
      {commands.length === 0 ? (
        <p className="inspector-hint m-0 text-[13px] leading-[1.55] text-ink-muted">{t('No commands recorded in this session.')}</p>
      ) : (
        <div className="process-list flex flex-col gap-1.5">
          {commands.map((cmd) => {
            const active = activeCommand(cmd)
            const isSelected = selectedId === cmd.id
            return (
              <div
                className={cn(
                  'process-row flex items-center gap-1 rounded-[9px] border p-1 transition-[border-color,background] duration-120',
                  isSelected ? 'selected border-line-strong bg-canvas' : 'border-line-subtle bg-canvas hover:border-line',
                )}
                key={cmd.id}
              >
                <button
                  type="button"
                  className="process-select flex min-w-0 flex-1 cursor-pointer items-center gap-2 rounded-[7px] border-0 bg-transparent px-2 py-1.5 text-left"
                  onClick={() => select(cmd.id)}
                >
                  <span
                    className={cn(
                      'process-dot h-2 w-2 shrink-0 rounded-full',
                      active ? 'bg-ok animate-[pulse_1.4s_infinite]' : cmd.status === 'failed' ? 'bg-danger' : 'bg-ink-faint',
                    )}
                  />
                  <span className="process-cmd min-w-0 flex-1 truncate font-mono text-[12px] text-ink" title={cmd.command_text}>{cmd.command_text}</span>
                  <span className="process-meta shrink-0 font-mono text-[11px] text-ink-muted">
                    {cmd.status}
                    {cmd.exit_code !== undefined ? ` (${cmd.exit_code})` : ''}
                  </span>
                </button>
                {active && (
                  <button
                    type="button"
                    className={cn(btnSubtleIcon, 'hover:not-disabled:bg-danger-bg hover:not-disabled:text-danger')}
                    aria-label={t('Stop')}
                    title={t('Stop')}
                    disabled={busy}
                    onClick={() => void stopCommand(cmd.id)}
                  >
                    <Square size={12} fill="currentColor" />
                  </button>
                )}
              </div>
            )
          })}
        </div>
      )}
      {output && selected && (
        <div className="process-log-wrap flex min-h-0 flex-1 flex-col overflow-hidden rounded-[10px] border border-line-subtle bg-canvas">
          <div className="process-log-head flex items-center justify-between gap-2 border-b border-line-subtle bg-subtle px-3 py-1.5 text-[12px] text-ink-secondary">
            <span className="process-log-title inline-flex items-center gap-1.5 font-mono text-[11.5px]">
              {selectedActive && <span className="process-live-dot h-1.5 w-1.5 rounded-full bg-ok animate-[pulse_1.3s_infinite]" aria-hidden="true" />}
              {selected.id.slice(0, 8)} · {selected.status}
            </span>
            <div className="process-log-actions flex items-center gap-1.5">
              <button
                type="button"
                className={cn(
                  'process-follow-btn cursor-pointer rounded-[6px] border px-2 py-0.5 text-[11.5px] font-medium transition-[background,color,border-color] duration-120',
                  followLog ? 'active border-accent bg-accent text-accent-fg' : 'border-line bg-canvas text-ink-secondary hover:text-ink',
                )}
                aria-pressed={followLog}
                onClick={() => setPages(followLog ? [output.cursor] : [])}
              >
                {t('Follow')}
              </button>
              <button type="button" className={btnPlain} onClick={reload}>
                <RefreshCw size={12} />
                <span>{t('Refresh')}</span>
              </button>
            </div>
          </div>
          {!output.screen && (output.cursor > 0 || output.next_cursor < output.end_cursor || !followLog) && (
            <div className="flex flex-wrap items-center gap-1 border-b border-line-subtle px-3 py-1.5 text-[11px] text-ink-muted">
              <button type="button" className={btnSubtleIcon} title={t('First page')} aria-label={t('First page')}
                disabled={output.cursor === 0} onClick={() => setPages([0])}><ChevronFirst size={14} /></button>
              <button type="button" className={btnSubtleIcon} title={t('Previous page')} aria-label={t('Previous page')}
                disabled={pages.length < 2} onClick={() => setPages(p => p.slice(0, -1))}><ChevronLeft size={14} /></button>
              <span className="flex-1 font-mono tabular-nums">[{output.cursor}, {output.next_cursor}) / {output.end_cursor} B</span>
              <button type="button" className={btnSubtleIcon} title={t('Next page')} aria-label={t('Next page')}
                disabled={output.next_cursor >= output.end_cursor || output.next_cursor <= output.cursor}
                onClick={() => setPages([...pages, output.next_cursor])}><ChevronRight size={14} /></button>
            </div>
          )}
          {output.gap && (
            <div className="px-3 py-1.5 text-[12px] text-ink-muted">
              {t('Bytes no longer retained')} [{output.gap.from}, {output.gap.to})
            </div>
          )}
          {output.error && <div className="px-3 py-1.5 text-[12px] text-danger">{output.error}</div>}
          {output.truncated && !output.gap && (
            <div className="px-3 py-1.5 text-[12px] text-ink-muted">{t('Captured output is incomplete.')}</div>
          )}
          <pre
            className="process-log m-0 max-h-[340px] flex-1 overflow-auto bg-code p-3 font-mono text-[12px] leading-[1.6] text-ink-secondary whitespace-pre-wrap [overflow-wrap:anywhere]"
            ref={logRef}
            onScroll={handleLogScroll}
          >
            {output.output || (selectedActive ? t('(no output yet)') : t('(no output)'))}
          </pre>
        </div>
      )}
    </div>
  )
}

function MCPInspector({
  client,
  sessionId,
  onInsertText,
  onOpenMCPSettings,
}: {
  client: RuntimeClient
  sessionId: string
  onInsertText?: (text: string) => void
  onOpenMCPSettings?: () => void
}) {
  const { t } = useTranslation()
  const [servers, setServers] = useState<MCPServerStatus[]>([])
  const [expanded, setExpanded] = useState<Record<string, {
    prompts: MCPPrompt[]
    resources: MCPResource[]
    templates: MCPResourceTemplate[]
  }>>({})
  const [activePromptKey, setActivePromptKey] = useState('')
  const [promptArgs, setPromptArgs] = useState<Record<string, string>>({})
  const [activeTemplateKey, setActiveTemplateKey] = useState('')
  const [templateVars, setTemplateVars] = useState<Record<string, string>>({})
  const [previewState, setPreviewState] = useState<{
    key: string
    title: string
    text: string
  } | null>(null)
  const [copiedKey, setCopiedKey] = useState('')
  const [loadingKey, setLoadingKey] = useState('')
  const [busy, setBusy] = useState(false)
  const [error, setError] = useState('')

  const load = useCallback(async () => {
    setBusy(true)
    setError('')
    try {
      const list = await client.request<MCPServerStatus[]>('mcp.servers')
      setServers(list ?? [])
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err))
    } finally {
      setBusy(false)
    }
  }, [client])

  useEffect(() => { void load() }, [load])

  const toggleServer = async (server: MCPServerStatus) => {
    setBusy(true)
    setError('')
    try {
      await client.request(server.enabled ? 'mcp.disable' : 'mcp.enable', { serverName: server.name })
      await load()
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err))
    } finally {
      setBusy(false)
    }
  }

  const inspectServer = async (server: MCPServerStatus) => {
    if (expanded[server.name]) {
      setExpanded((prev) => {
        const next = { ...prev }
        delete next[server.name]
        return next
      })
      return
    }
    if (!server.connected || !sessionId) return
    setLoadingKey(`server:${server.name}`)
    setError('')
    try {
      const [prompts, resources, templates] = await Promise.all([
        client.request<MCPPrompt[]>('mcp.listPrompts', { sessionId, serverName: server.name }).catch(() => []),
        client.request<MCPResource[]>('mcp.listResources', { sessionId, serverName: server.name }).catch(() => []),
        client.request<MCPResourceTemplate[]>('mcp.listResourceTemplates', { sessionId, serverName: server.name }).catch(() => []),
      ])
      setExpanded((prev) => ({
        ...prev,
        [server.name]: { prompts: prompts ?? [], resources: resources ?? [], templates: templates ?? [] },
      }))
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err))
    } finally {
      setLoadingKey('')
    }
  }

  const fetchPromptPreview = async (serverName: string, prompt: MCPPrompt) => {
    if (!sessionId) return
    const key = `${serverName}:prompt:${prompt.name}`
    setLoadingKey(key)
    setError('')
    try {
      const args: Record<string, string> = {}
      for (const arg of prompt.arguments ?? []) {
        const val = (promptArgs[`${key}:${arg.name}`] ?? '').trim()
        if (val) args[arg.name] = val
      }
      const res = await client.request<MCPPromptResult>('mcp.getPrompt', {
        sessionId,
        serverName,
        promptName: prompt.name,
        ...(Object.keys(args).length ? { arguments: args } : {}),
      })
      const text = extractResponseInputText(res?.input) || res?.description || ''
      setPreviewState({ key, title: prompt.title || prompt.name, text })
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err))
    } finally {
      setLoadingKey('')
    }
  }

  const readResourcePreview = async (serverName: string, key: string, title: string, uri: string) => {
    if (!sessionId || !uri.trim()) return
    setLoadingKey(key)
    setError('')
    try {
      const res = await client.request<unknown>('mcp.readResource', {
        sessionId,
        serverName,
        uri: uri.trim(),
      })
      setPreviewState({ key, title, text: extractResponseInputText(res) })
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err))
    } finally {
      setLoadingKey('')
    }
  }

  const copyPreview = async (key: string, text: string) => {
    try {
      await navigator.clipboard?.writeText(text)
      setCopiedKey(key)
      window.setTimeout(() => setCopiedKey((cur) => (cur === key ? '' : cur)), 1500)
    } catch {
      /* ignore clipboard unavailability */
    }
  }

  const renderPreview = (key: string) => {
    if (!previewState || previewState.key !== key) return null
    return (
      <div className="mcp-detail-drawer mt-2 overflow-hidden rounded-[9px] border border-line-subtle bg-canvas">
        <div className="mcp-preview-head flex items-center justify-between gap-2 border-b border-line-subtle bg-subtle px-2.5 py-1.5 text-[12px] font-medium text-ink">
          <span className="truncate">{previewState.title}</span>
          <div className="mcp-preview-actions flex shrink-0 items-center gap-1.5">
            <button type="button" className={btnPlain} onClick={() => void copyPreview(key, previewState.text)}>
              {copiedKey === key ? <Check size={12} /> : <Copy size={12} />}
              <span>{t(copiedKey === key ? 'Copied' : 'Copy')}</span>
            </button>
            {onInsertText && previewState.text.trim() && (
              <button
                type="button"
                className={btnPrimaryCompact}
                onClick={() => onInsertText(previewState.text)}
              >
                {t('Insert into composer')}
              </button>
            )}
          </div>
        </div>
        <pre className="mcp-preview-pre m-0 max-h-[240px] overflow-auto bg-code p-2.5 font-mono text-[11.5px] leading-[1.55] text-ink-secondary whitespace-pre-wrap [overflow-wrap:anywhere]">
          {previewState.text || t('(empty)')}
        </pre>
      </div>
    )
  }

  return (
    <div className="inspector-pane flex min-h-0 flex-1 flex-col gap-3.5 overflow-y-auto p-4">
      <div className="inspector-head flex items-center justify-between">
        <h3 className="m-0 text-[14px] font-semibold text-ink">{t('MCP servers')}</h3>
        <div className="inspector-head-actions flex items-center gap-1">
          {onOpenMCPSettings && (
            <button type="button" className={btnPlain} onClick={onOpenMCPSettings}>
              <Settings size={12} aria-hidden="true" />
              <span>{t('Configure')}</span>
            </button>
          )}
          <button type="button" className={btnSubtleIcon} aria-label={t('Refresh')} disabled={busy} onClick={() => void load()}>
            <RefreshCw size={13} className={busy ? 'spin' : undefined} />
          </button>
        </div>
      </div>
      {error && <div className={cn('form-error', bannerError)} role="alert">{error}</div>}
      {servers.length === 0 ? (
        <p className="inspector-hint m-0 text-[13px] leading-[1.55] text-ink-muted">{t('No MCP servers configured in Core.')}</p>
      ) : (
        <div className="mcp-list flex flex-col gap-2.5">
          {servers.map((server) => {
            const details = expanded[server.name]
            const loadingThis = loadingKey === `server:${server.name}`
            return (
              <div className="mcp-card flex flex-col gap-2 rounded-[11px] border border-line-subtle bg-canvas p-3" key={server.name}>
                <div className="mcp-card-head flex items-center justify-between gap-2">
                  <button
                    type="button"
                    className="mcp-title-btn flex min-w-0 flex-1 cursor-pointer items-center gap-1.5 border-0 bg-transparent p-0 text-left text-[13px] text-ink"
                    onClick={() => void inspectServer(server)}
                  >
                    {server.connected && <ChevronRight size={13} className={cn('shrink-0 text-ink-muted transition-transform duration-150', details && 'rotate-90')} />}
                    <strong className="truncate font-semibold">{server.name}</strong>
                    <span className="mcp-meta shrink-0 font-mono text-[11px] text-ink-muted">{server.transport} · {server.toolCount} {t('tools')}</span>
                  </button>
                  <button
                    type="button"
                    className={server.enabled ? btnSecondary : btnPrimaryCompact}
                    disabled={busy}
                    onClick={() => void toggleServer(server)}
                  >
                    {t(server.enabled ? 'Disable' : 'Enable')}
                  </button>
                </div>
                {(server.endpoint || server.command) && (
                  <div className="mcp-endpoint truncate font-mono text-[11.5px] text-ink-muted">{server.endpoint || server.command}</div>
                )}
                {server.lastError && <div className="mcp-error text-[12px] text-danger">{server.lastError}</div>}
                {loadingThis && <div className="mcp-item text-[12px] text-ink-muted">{t('Loading…')}</div>}
                {details && (
                  <div className="mcp-details flex flex-col gap-2.5 border-t border-line-subtle pt-2.5">
                    <div className="flex flex-col gap-1">
                      <span className="mcp-section-label text-[11px] font-semibold text-ink-muted">{t('Prompts')}: {details.prompts.length}</span>
                      {details.prompts.map((p) => {
                        const pKey = `${server.name}:prompt:${p.name}`
                        const isOpen = activePromptKey === pKey
                        const isBusy = loadingKey === pKey
                        return (
                          <div className="mcp-interactive-item flex flex-col gap-1" key={p.name}>
                            <button
                              type="button"
                              className={cn(
                                'mcp-item-btn flex w-full cursor-pointer items-center gap-1.5 rounded-[7px] border-0 px-2 py-1.5 text-left text-[12.5px] transition-[background] duration-120 hover:bg-hover',
                                isOpen ? 'active bg-muted text-ink font-medium' : 'bg-transparent text-ink-secondary',
                              )}
                              onClick={() => {
                                if ((p.arguments?.length ?? 0) > 0) {
                                  setActivePromptKey((cur) => (cur === pKey ? '' : pKey))
                                } else {
                                  setActivePromptKey(pKey)
                                  void fetchPromptPreview(server.name, p)
                                }
                              }}
                            >
                              <ChevronRight size={12} className={cn('shrink-0 transition-transform duration-150', isOpen && 'rotate-90')} />
                              <span className="truncate text-ink">{p.title || p.name}</span>
                              {p.description && <small className="min-w-0 flex-1 truncate text-[11px] text-ink-muted">{p.description}</small>}
                            </button>
                            {isOpen && (
                              <div className="mcp-arg-panel flex flex-col gap-2 rounded-[8px] border border-line-subtle bg-subtle p-2.5">
                                {(p.arguments ?? []).map((arg) => (
                                  <label className="mcp-arg-field flex flex-col gap-1 text-[11.5px] text-ink-secondary" key={arg.name}>
                                    <span>
                                      {arg.name}{arg.required ? ' *' : ''}
                                      {arg.description ? ` — ${arg.description}` : ''}
                                    </span>
                                    <input
                                      type="text"
                                      className={cn(fieldInput, 'h-[31px] text-[12px]')}
                                      value={promptArgs[`${pKey}:${arg.name}`] ?? ''}
                                      disabled={isBusy}
                                      onChange={(event) => setPromptArgs((prev) => ({
                                        ...prev,
                                        [`${pKey}:${arg.name}`]: event.target.value,
                                      }))}
                                    />
                                  </label>
                                ))}
                                <button
                                  type="button"
                                  className={btnSecondary}
                                  disabled={isBusy}
                                  onClick={() => void fetchPromptPreview(server.name, p)}
                                >
                                  {isBusy ? t('Loading…') : t('Load prompt')}
                                </button>
                                {renderPreview(pKey)}
                              </div>
                            )}
                          </div>
                        )
                      })}
                    </div>

                    <div className="flex flex-col gap-1">
                      <span className="mcp-section-label text-[11px] font-semibold text-ink-muted">{t('Resources')}: {details.resources.length}</span>
                      {details.resources.map((r) => {
                        const rKey = `${server.name}:res:${r.uri}`
                        const isBusy = loadingKey === rKey
                        const isSelected = previewState?.key === rKey
                        return (
                          <div className="mcp-interactive-item flex flex-col gap-1" key={r.uri}>
                            <button
                              type="button"
                              className={cn(
                                'mcp-item-btn flex w-full cursor-pointer items-center gap-1.5 rounded-[7px] border-0 px-2 py-1.5 text-left text-[12.5px] transition-[background] duration-120 hover:bg-hover',
                                isSelected ? 'active bg-muted text-ink font-medium' : 'bg-transparent text-ink-secondary',
                              )}
                              disabled={isBusy}
                              onClick={() => void readResourcePreview(server.name, rKey, r.title || r.name || r.uri, r.uri)}
                            >
                              <ChevronRight size={12} className={cn('shrink-0 transition-transform duration-150', isSelected && 'rotate-90')} />
                              <span className="truncate text-ink">{r.title || r.name || r.uri}</span>
                              <small className="min-w-0 flex-1 truncate font-mono text-[11px] text-ink-muted">{r.mimeType || r.uri}</small>
                            </button>
                            {renderPreview(rKey)}
                          </div>
                        )
                      })}
                    </div>

                    {details.templates.length > 0 && (
                      <div className="flex flex-col gap-1">
                        <span className="mcp-section-label text-[11px] font-semibold text-ink-muted">{t('Resource templates')}: {details.templates.length}</span>
                        {details.templates.map((tpl) => {
                          const tKey = `${server.name}:tpl:${tpl.uriTemplate}`
                          const isOpen = activeTemplateKey === tKey
                          const params = parseTemplateParams(tpl.uriTemplate)
                          const resolved = resolveUriTemplate(
                            tpl.uriTemplate,
                            Object.fromEntries(params.map((name) => [name, templateVars[`${tKey}:${name}`] ?? ''])),
                          )
                          const isBusy = loadingKey === tKey
                          return (
                            <div className="mcp-interactive-item flex flex-col gap-1" key={tpl.uriTemplate}>
                              <button
                                type="button"
                                className={cn(
                                  'mcp-item-btn flex w-full cursor-pointer items-center gap-1.5 rounded-[7px] border-0 px-2 py-1.5 text-left text-[12.5px] transition-[background] duration-120 hover:bg-hover',
                                  isOpen ? 'active bg-muted text-ink font-medium' : 'bg-transparent text-ink-secondary',
                                )}
                                onClick={() => setActiveTemplateKey((cur) => (cur === tKey ? '' : tKey))}
                              >
                                <ChevronRight size={12} className={cn('shrink-0 transition-transform duration-150', isOpen && 'rotate-90')} />
                                <span className="truncate text-ink">{tpl.title || tpl.name || tpl.uriTemplate}</span>
                                <small className="min-w-0 flex-1 truncate font-mono text-[11px] text-ink-muted">{tpl.uriTemplate}</small>
                              </button>
                              {isOpen && (
                                <div className="mcp-arg-panel flex flex-col gap-2 rounded-[8px] border border-line-subtle bg-subtle p-2.5">
                                  {params.map((param) => (
                                    <label className="mcp-arg-field flex flex-col gap-1 text-[11.5px] text-ink-secondary" key={param}>
                                      <span>{param}</span>
                                      <input
                                        type="text"
                                        className={cn(fieldInput, 'h-[31px] text-[12px]')}
                                        value={templateVars[`${tKey}:${param}`] ?? ''}
                                        disabled={isBusy}
                                        onChange={(event) => setTemplateVars((prev) => ({
                                          ...prev,
                                          [`${tKey}:${param}`]: event.target.value,
                                        }))}
                                      />
                                    </label>
                                  ))}
                                  <div className="mcp-resolved-uri truncate font-mono text-[11px] text-ink-muted">{resolved}</div>
                                  <button
                                    type="button"
                                    className={btnSecondary}
                                    disabled={isBusy}
                                    onClick={() => void readResourcePreview(server.name, tKey, tpl.title || tpl.name || resolved, resolved)}
                                  >
                                    {isBusy ? t('Loading…') : t('Read resource')}
                                  </button>
                                  {renderPreview(tKey)}
                                </div>
                              )}
                            </div>
                          )
                        })}
                      </div>
                    )}
                  </div>
                )}
              </div>
            )
          })}
        </div>
      )}
    </div>
  )
}

const EFFORT_LABELS: ReadonlyArray<{ value: string; label: string }> = [
  { value: '', label: 'Auto' },
  { value: 'none', label: 'None' },
  { value: 'minimal', label: 'Minimal' },
  { value: 'low', label: 'Low' },
  { value: 'medium', label: 'Medium' },
  { value: 'high', label: 'High' },
  { value: 'xhigh', label: 'XHigh' },
  { value: 'max', label: 'Max' },
]

const PERM_LABEL: Record<string, string> = {
  'read-only': 'Read-only',
  workspace: 'Workspace',
  auto: 'Auto review',
  'full-access': 'Full access',
}

function ContextInspector({
  taskChanges,
  activeSession,
  runtime,
  models,
  capabilities,
  onChangeReasoningEffort,
  liveContext,
  permissionMode,
  allowedPermissionModes,
  onChangePermissionMode,
}: {
  taskChanges?: ReactNode
  activeSession: SessionSummary | null
  runtime: RuntimeState
  models: ModelOption[]
  capabilities: string[]
  onChangeReasoningEffort?: (effort: string) => void
  liveContext?: LiveContextOverride
  permissionMode?: string
  allowedPermissionModes?: string[]
  onChangePermissionMode?: (mode: string) => void
}) {
  const { t } = useTranslation()
  const selectedProfile = activeSession?.settings.modelProfile || ''
  const modelOption = models.find((m) => m.profile === selectedProfile)
  const metrics = deriveSessionUsageMetrics({ session: activeSession, runtime, modelOption, liveContext })
  const contextLimit = metrics.contextWindow
  const contextPct = metrics.contextPct
  const busy = runtime.task.status === 'running' || runtime.task.status === 'queued' || runtime.task.status === 'paused' || runtime.queue.length > 0
  const currentEffort = activeSession?.settings.reasoningEffort || ''
  const currentEffortLabel = EFFORT_LABELS.find((e) => e.value === currentEffort)?.label ?? currentEffort
  const permModes = allowedPermissionModes?.length ? allowedPermissionModes : ['read-only', 'workspace', 'full-access']

  const kvRowCls = 'flex items-center justify-between gap-2 text-[12.5px] text-ink-secondary [&_code]:truncate [&_code]:font-mono [&_code]:text-[11.5px] [&_code]:text-ink'

  return (
    <div className="inspector-pane flex min-h-0 flex-1 flex-col gap-3.5 overflow-y-auto p-4">
      <div className="inspector-head flex items-center justify-between">
        <h3 className="m-0 text-[14px] font-semibold text-ink">{t('Context & runtime')}</h3>
      </div>

      <div className={cn('inspector-section flex flex-col gap-2 p-3', subtleCard, 'bg-canvas')}>
        <div className={kvRowCls}><span>{t('Session ID')}</span><code>{activeSession?.id ?? '-'}</code></div>
        <div className={kvRowCls}><span>{t('Model')}</span><code>{modelOption?.displayName || modelOption?.model || selectedProfile || '-'}</code></div>
        <div className={kvRowCls}>
          <span>{t('Reasoning effort')}</span>
          {onChangeReasoningEffort ? (
            <select
              className={cn('inspector-select', fieldSelect, 'h-[28px] w-auto max-w-[170px] text-[12px]')}
              aria-label={t('Reasoning effort')}
              value={currentEffort}
              disabled={!activeSession || busy}
              onChange={(e) => onChangeReasoningEffort(e.target.value)}
            >
              {EFFORT_LABELS.map((item) => (
                <option key={item.value || 'auto'} value={item.value}>{item.label}</option>
              ))}
            </select>
          ) : (
            <code>{currentEffortLabel}</code>
          )}
        </div>
        {capabilities.includes('permission.manage') && permissionMode && (
          <div className={kvRowCls}>
            <span>{t('Permission mode')}</span>
            {onChangePermissionMode ? (
              <select
                className={cn('inspector-select', fieldSelect, 'h-[28px] w-auto max-w-[170px] text-[12px]')}
                aria-label={t('Permission mode')}
                value={permissionMode}
                disabled={busy}
                onChange={(e) => onChangePermissionMode(e.target.value)}
              >
                {permModes.map((mode) => (
                  <option key={mode} value={mode}>{t(PERM_LABEL[mode] ?? mode)} ({mode})</option>
                ))}
              </select>
            ) : (
              <code>{t(PERM_LABEL[permissionMode] ?? permissionMode)}</code>
            )}
          </div>
        )}
        <div className={kvRowCls}><span>{t('Task state')}</span><code>{t(runtime.task.status || 'idle')}</code></div>
        <div className={kvRowCls}><span>{t('Queued turns')}</span><code>{runtime.queue.length}</code></div>
      </div>

      {taskChanges}

      {metrics.hasUsage && (
        <div className={cn('inspector-section flex flex-col gap-2 p-3', subtleCard, 'bg-canvas')}>
          <div className="kv-title flex items-center gap-1.5 text-[12px] font-semibold text-ink"><Cpu size={13} aria-hidden="true" /><span>{t('Token usage')}</span></div>
          {contextLimit > 0 && (
            <>
              <div className={kvRowCls}>
                <span>{t('Context window')}</span>
                {metrics.compacting ? (
                  <code>{t('Compacting')}…</code>
                ) : (
                  <code title={`${metrics.usedContext.toLocaleString()} / ${contextLimit.toLocaleString()}`}>{formatTokenCount(metrics.usedContext)} / {formatTokenCount(contextLimit)} ({contextPct}%)</code>
                )}
              </div>
              <div className="meter-track h-1.5 w-full overflow-hidden rounded-full bg-muted" aria-hidden="true">
                <div className="meter-fill h-full rounded-full bg-ink transition-[width] duration-200" style={{ width: `${contextPct}%` }} />
              </div>
            </>
          )}
          <div className={kvRowCls}><span>{t('Input tokens')}</span><code title={metrics.input.toLocaleString()}>{formatTokenCount(metrics.input)}</code></div>
          <div className={kvRowCls}><span>{t('Output tokens')}</span><code title={metrics.output.toLocaleString()}>{formatTokenCount(metrics.output)}</code></div>
          <div className={kvRowCls}><span>{t('Cached input')}</span><code title={metrics.cachePct === null ? undefined : metrics.cached.toLocaleString()}>{formatCachedInput(metrics.cached, metrics.cachePct)}</code></div>
          {metrics.reasoning > 0 && <div className={kvRowCls}><span>{t('Reasoning tokens')}</span><code title={metrics.reasoning.toLocaleString()}>{formatTokenCount(metrics.reasoning)}</code></div>}
          <div className={kvRowCls}><span>{t('Total tokens')}</span><code title={metrics.total.toLocaleString()}>{formatTokenCount(metrics.total)}</code></div>
        </div>
      )}

      <div className={cn('inspector-section flex flex-col gap-2 p-3', subtleCard, 'bg-canvas')}>
        <div className="kv-title flex items-center gap-1.5 text-[12px] font-semibold text-ink"><span>{t('Core capabilities')} ({capabilities.length})</span></div>
        <div className="cap-pills flex flex-wrap gap-1.5">
          {capabilities.map((cap) => (
            <span className="cap-pill rounded-[6px] border border-line-subtle bg-subtle px-2 py-0.5 font-mono text-[11px] text-ink-secondary" key={cap}>{cap}</span>
          ))}
        </div>
      </div>
    </div>
  )
}
