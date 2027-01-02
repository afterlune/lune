import test from 'node:test'
import { readFileSync } from 'node:fs'
import { SubmissionRecovery, recoveryScope } from '../src/renderer/submission-recovery.ts'
import assert from 'node:assert/strict'
import { draftScope, SessionDrafts } from '../src/renderer/session-drafts.ts'
import { AnswerScroll } from '../src/renderer/answer-scroll.ts'
import { StreamStore } from '../src/renderer/stream-store.ts'
import { readLimitedResponseBody } from '../src/shared/response-body.ts'
import { providerOriginsDiffer } from '../src/shared/provider-origin.ts'

import {
  applyUsageEvent,
  deriveSessionUsageMetrics,
  formatTokenCount, formatCachedInput, compactionElapsed, compactionSize,
} from '../src/renderer/usage-metrics.ts'
import {
  loadLastSessionSettings,
  remotePreferenceScope,
  saveLastSessionSettings,
} from '../src/renderer/session-defaults.ts'
import { deriveAgentSnapshots, parseSubagentHistory } from '../src/renderer/agent-state.ts'
import { restoreHistoryAttachments } from '../src/renderer/attachments.ts'
import { isComposingKey } from '../src/renderer/ui.ts'

test('shortcuts leave candidate selection to the IME, including the final keydown', () => {
  assert.equal(isComposingKey({ isComposing: true, keyCode: 13 }), true)
  assert.equal(isComposingKey({ isComposing: true, keyCode: 40 }), true)
  assert.equal(isComposingKey({ isComposing: false, keyCode: 229 }), true)
  assert.equal(isComposingKey({ isComposing: false, keyCode: 13 }), false)
})

test('providerOriginsDiffer ignores paths and default ports but detects scheme/host/port changes', () => {
  assert.equal(providerOriginsDiffer('HTTPS://API.Example.com:443/v1', 'https://api.example.com/v2'), false)
  assert.equal(providerOriginsDiffer('https://api.example.com/v1', 'http://api.example.com/v1'), true)
  assert.equal(providerOriginsDiffer('https://api.example.com/v1', 'https://api.example.com:8443/v1'), true)
  assert.equal(providerOriginsDiffer('https://user:secret@api.example.com/v1', 'https://other.example.com/v1'), true)
  assert.equal(providerOriginsDiffer('https://user:secret@api.example.com/v1', 'https://user:secret@api.example.com/v1'), false)
})

test('readLimitedResponseBody decodes within the byte limit', async () => {
  assert.equal(await readLimitedResponseBody(new Response('hello 🌙'), 16), 'hello 🌙')
})

test('readLimitedResponseBody cancels a response when streamed bytes exceed the limit', async () => {
  let cancelled = false
  const body = new ReadableStream({
    start(controller) { controller.enqueue(new TextEncoder().encode('too large')) },
    cancel() { cancelled = true },
  })
  await assert.rejects(() => readLimitedResponseBody(new Response(body), 4), /response is too large/)
  assert.equal(cancelled, true)
})

test('compaction marks opaque checkpoint estimates and omits unavailable counts', () => {
  assert.equal(compactionSize('server', 12000, 320), '12K → ~320')
  assert.equal(compactionSize('local', 12000, 320), '12K → 320')
  assert.equal(compactionSize('server', 12000), '')
})

test('formatTokenCount handles 0, raw integers, K, M boundary, and rounding', () => {
  assert.equal(formatTokenCount(undefined), '0')
  assert.equal(formatTokenCount(null), '0')
  assert.equal(formatTokenCount(0), '0')
  assert.equal(formatTokenCount(-5), '0')
  assert.equal(formatTokenCount(512), '512')
  assert.equal(formatTokenCount(999), '999')
  assert.equal(formatTokenCount(1_000), '1K')
  assert.equal(formatTokenCount(1_240), '1.2K')
  assert.equal(formatTokenCount(18_500), '18.5K')
  assert.equal(formatTokenCount(200_000), '200K')
  assert.equal(formatTokenCount(999_949), '999.9K')
  assert.equal(formatTokenCount(999_950), '1M')
  assert.equal(formatTokenCount(1_000_000), '1M')
  assert.equal(formatTokenCount(1_250_000), '1.3M')
})

function projectedUsage(request, input, output, cached, cache_input, event) {
  const record = { request, execution_id: event.executionId, provider: event.provider, agent_id: event.agentId, purpose: event.usagePurpose, usage: event.usage,
    timing: event.timing, model: event.model, model_profile: event.modelProfile, context_window: event.contextWindow }
  const session = { requests: request, input, output, total: input + output, cached, cache_input }
  const agent = { input: event.usage.input_tokens, output: event.usage.output_tokens, cached: event.usage.input_tokens_details?.cached_tokens,
    cache_input: event.usage.input_tokens, speed: event.speed }
  return { kind: 'usage', usageUpdate: { record, session, agent, task: session, recentLimit: 200 } }
}

test('usage suffix retains host ordinals on reconnect and ignores older events', () => {
  const initial = {sessionUsage: {requests: 350}, usageRequests: Array.from({length: 200}, (_, i) => ({request: i + 151}))}
  const event = projectedUsage(351, 892, 37, 123, 892, {usage: {input_tokens: 9}})
  const updated = applyUsageEvent(initial, event)
  assert.equal(updated.usageRequests.length, 200)
  assert.equal(updated.usageRequests[0].request, 152)
  assert.equal(updated.usageRequests.at(-1).request, 351)
  assert.equal(updated.sessionUsage.input, 892)
  assert.equal(applyUsageEvent(updated, event), updated)
})

test('applyUsageEvent + deriveSessionUsageMetrics tracks totals, subagents, lead context, and compaction', () => {
  const baseSession = {
    id: 's1',
    updatedAt: '2026-11-25T00:00:00Z',
    title: 'Test',
    archived: false,
    settings: { modelProfile: 'alpha', reasoningEffort: '' },
    sessionUsage: {
      requests: 2,
      measured: 2,
      input: 100_000,
      output: 4_000,
      reasoning: 0,
      total: 104_000,
      cached: 50_000,
      cache_input: 100_000,
    },
    usageRequests: [
      {
        request: 1,
        request_id: 'r1',
        available: true,
        agent_id: 'lead',
        purpose: 'main',
        usage: { input_tokens: 40_000, output_tokens: 2_000, total_tokens: 42_000 },
        context_window: 200_000,
      },
      {
        request: 2,
        request_id: 'r2',
        available: true,
        agent_id: 'worker-1',
        purpose: 'subagent',
        usage: { input_tokens: 60_000, output_tokens: 2_000, total_tokens: 62_000 },
      },
    ],
  }

  const runtime = { task: { status: 'running' }, queue: [] }
  const initial = deriveSessionUsageMetrics({ session: baseSession, runtime })
  assert.equal(initial.usedContext, 40_000)
  assert.equal(initial.contextWindow, 200_000)
  assert.equal(initial.contextPct, 20)
  assert.equal(initial.cachePct, 50)
  assert.equal(initial.total, 104_000)

  const afterSub = applyUsageEvent(baseSession, projectedUsage(3, 190000, 5000, 130000, 190000, {
    kind: 'usage',
    cursor: 10,
    requestId: 'r3',
    agentId: 'worker-2',
    usagePurpose: 'subagent',
    usage: {
      input_tokens: 90_000,
      input_tokens_details: { cache_reported: true, cached_tokens: 80_000 },
      output_tokens: 1_000,
      total_tokens: 91_000,
    },
  }))
  const subMetrics = deriveSessionUsageMetrics({ session: afterSub, runtime })
  assert.equal(subMetrics.usedContext, 40_000)
  assert.equal(subMetrics.input, 190_000)
  assert.equal(subMetrics.cached, 130_000)
  assert.equal(subMetrics.total, 195_000)

  const afterLead = applyUsageEvent(afterSub, projectedUsage(4, 272000, 7000, 190000, 272000, {
    kind: 'usage',
    cursor: 11,
    requestId: 'r4',
    agentId: 'lead',
    usagePurpose: 'main',
    contextWindow: 200_000,
    provider: 'openai',
    modelProfile: 'alpha',
    model: 'alpha-v1',
    usage: {
      input_tokens: 82_000,
      input_tokens_details: { cache_reported: true, cached_tokens: 60_000 },
      output_tokens: 2_000,
      total_tokens: 84_000,
    },
  }))
  const leadMetrics = deriveSessionUsageMetrics({ session: afterLead, runtime })
  assert.equal(leadMetrics.usedContext, 82_000)
  assert.equal(leadMetrics.contextPct, 41)
  assert.equal(afterLead.usageRequests.at(-1)?.model, 'alpha-v1')

  const progress = deriveSessionUsageMetrics({ session: afterLead, runtime, liveContext: { compactingSince: 1000 } })
  assert.equal(progress.compactingSince, 1000)
  assert.equal(compactionElapsed(1000, 950), '0s')
  assert.equal(compactionElapsed(1000, 8100), '7s')
  assert.equal(compactionElapsed(1000, 66000), '1m 5s')
  assert.equal(compactionElapsed(1000, 3601000), '1h')
  const compacted = deriveSessionUsageMetrics({
    session: afterLead,
    runtime,
    liveContext: { afterTokens: 24_000 },
  })
  assert.equal(compacted.compactingSince, undefined)
  assert.equal(compacted.usedContext, 24_000)
  assert.equal(compacted.contextPct, 12)


})

test('remote model preferences are isolated and preserve explicit Auto', () => {
  const a = remotePreferenceScope('wss://one.invalid', 'ws1')
  saveLastSessionSettings(a, { modelProfile: 'beta', reasoningEffort: 'high' })
  assert.equal(loadLastSessionSettings(a)?.reasoningEffort, 'high')
  saveLastSessionSettings(a, { reasoningEffort: '' })
  assert.equal(loadLastSessionSettings(a)?.modelProfile, 'beta')
  assert.equal(loadLastSessionSettings(a)?.reasoningEffort, '')
  assert.equal(loadLastSessionSettings(remotePreferenceScope('wss://one.invalid','ws2')), null)
  assert.equal(loadLastSessionSettings(remotePreferenceScope('wss://two.invalid','ws1')), null)
})

test('remote preference writes never re-publish an unrelated field', () => {
  const scope = remotePreferenceScope('wss://model.invalid', 'project')
  const storage = new Map()
  const original = Object.getOwnPropertyDescriptor(globalThis, 'localStorage')
  Object.defineProperty(globalThis, 'localStorage', { configurable: true, value: {
    getItem: name => storage.get(name) ?? null,
    setItem: (name, value) => storage.set(name, value),
  } })
  try {
    assert.ok(saveLastSessionSettings(scope, { modelProfile: 'first' }))
    const modelKey = [...storage.keys()][0]
    storage.set(modelKey, 'second')
    assert.ok(saveLastSessionSettings(scope, { reasoningEffort: '' }))
    assert.equal(storage.size, 2)
    assert.deepEqual(loadLastSessionSettings(scope), { modelProfile: 'second', reasoningEffort: '' })
    globalThis.localStorage.setItem = () => { throw new Error('quota') }
    assert.equal(saveLastSessionSettings(scope, { reasoningEffort: 'high' }), false)
    assert.equal(loadLastSessionSettings(scope).modelProfile, 'second')
  } finally {
    if (original) Object.defineProperty(globalThis, 'localStorage', original)
    else delete globalThis.localStorage
  }
})

test('parseSubagentHistory & deriveAgentSnapshots aggregate live + historical subagents and usage', () => {
  const timeline = [
    { kind: 'message', id: 'u1', role: 'user', text: 'Inspect codebase in parallel' },
    {
      kind: 'tool_round',
      id: 't1',
      calls: [
        {
          callId: 'c1',
          name: 'subagent',
          arguments: JSON.stringify({ model: 'flash', task: 'Read backend handlers' }),
          output: JSON.stringify({ id: 'research', model: 'flash', mode: 'task', text: 'Found 3 HTTP routes.' }),
        },
        {
          callId: 'review',
          name: 'subagent',
          arguments: JSON.stringify({ mode: 'fork', model: 'pro', task: 'Check permission checks' }),
          output: 'request timed out',
          failed: true,
        },
      ],
    },
  ]

  const parsed = parseSubagentHistory(timeline)
  assert.equal(parsed.length, 2)
  assert.equal(parsed[0].id, 'lead/research')
  assert.equal(parsed[0].status, 'completed')
  assert.equal(parsed[0].contextMode, 'task')
  assert.equal(parsed[0].outputText, 'Found 3 HTTP routes.')
  assert.equal(parsed[1].id, 'lead/review')
  assert.equal(parsed[1].status, 'failed')
  assert.equal(parsed[1].error, 'request timed out')

  let session = {
    id: 'sess-a',
    updatedAt: '2026-11-25T00:00:00Z',
    title: 'Agents test',
    archived: false,
    settings: { modelProfile: 'pro' },
    sessionUsage: { requests: 1, measured: 1, input: 10_000, output: 500, reasoning: 0, total: 10_500, cached: 5_000 },
    agentUsage: {
      lead: { requests: 1, measured: 1, input: 10_000, output: 500, reasoning: 0, total: 10_500, cached: 5_000 },
    },
    usageRequests: [
      {
        request: 1,
        request_id: 'lead-1',
        available: true,
        agent_id: 'lead',
        purpose: 'main',
        model_profile: 'pro',
        context_window: 200_000,
        usage: { input_tokens: 10_000, input_tokens_details: { cache_reported: true, cached_tokens: 5_000 }, output_tokens: 500, total_tokens: 10_500 },
      },
    ],
  }

  session = applyUsageEvent(session, projectedUsage(2, 42000, 1700, 21000, 42000, {
    kind: 'usage',
    cursor: 20,
    requestId: 'sub-1',
    agentId: 'lead/research',
    usagePurpose: 'subagent',
    modelProfile: 'flash',
    contextWindow: 128_000,
    usage: { input_tokens: 32_000, input_tokens_details: { cache_reported: true, cached_tokens: 16_000 }, output_tokens: 1_200, total_tokens: 33_200 },
  }))

  const snaps = deriveAgentSnapshots({
    session,
    timeline,
    liveAgents: [
      {
        id: 'lead/research',
        name: 'research',
        role: 'worker',
        task: 'Read backend handlers',
        status: 'running',
        activity: 'Generating response',
        toolCount: 2,
        tools: [{ id: 'tool-1', name: 'read_file', status: 'completed', durationMs: 42 }],
        startedAt: Date.now() - 1000,
        outputText: 'Live partial answer',
      },
    ],
    runtime: { task: { status: 'running', modelProfile: 'pro', contextWindow: 200_000 }, queue: [] },
    models: [
      { profile: 'pro', provider: 'deepseek', model: 'deepseek-pro', contextWindow: 200_000 },
      { profile: 'flash', provider: 'deepseek', model: 'deepseek-flash', contextWindow: 128_000 },
    ],
    taskIsRunning: true,
  })

  assert.equal(snaps.length, 3)
  assert.equal(snaps[0].isLead, true)
  assert.equal(snaps[0].totalTokens, 10_500)
  assert.equal(snaps[1].id, 'lead/research')
  assert.equal(snaps[1].status, 'running')
  assert.equal(snaps[1].usedContext, 32_000)
  assert.equal(snaps[1].contextPct, 25)
  assert.equal(snaps[1].outputText, 'Live partial answer')
  assert.equal(snaps[1].toolCount, 2)
  assert.equal(snaps[2].id, 'lead/review')
  assert.equal(snaps[2].status, 'failed')
})

test('agent speeds use Core snapshots and persist across executions', () => {
  const speed = { provider: 'p', model: 'a', version: 3, executionId: 'run', generationTPS: 300, throughputTPS: 200, requests: 1, outputTokens: 1200, reasoningTokens: 0 }
  const session = applyUsageEvent({ id: 's', settings: { modelProfile: 'test' } }, projectedUsage(1, 0, 1200, 0, 0, {
    kind: 'usage', executionId: 'run', agentId: 'lead', usagePurpose: 'main', provider: 'p', model: 'a', speed,
    timing: { ttftMs: 2000, generationDurationMs: 4000 }, usage: { output_tokens: 1200 },
  }))
  const args = { session, timeline: [], models: [], liveAgents: [], runtime: { task: { status: 'running', executionId: 'run' }, queue: [] }, taskIsRunning: true }
  assert.equal(session.usageRequests[0].timing.ttftMs, 2000)
  assert.equal(deriveAgentSnapshots(args)[0].tokensPerSecond, 300)
  args.runtime.task.executionId = 'next'
  assert.equal(deriveAgentSnapshots(args)[0].tokensPerSecond, 300)
  args.taskIsRunning = false
  args.models = [{ profile: 'test', provider: 'p', model: 'b' }]
  assert.equal(deriveAgentSnapshots(args)[0].tokensPerSecond, undefined)
  args.models[0].model = 'a'
  assert.equal(deriveAgentSnapshots(args)[0].tokensPerSecond, 300)
  delete speed.version
  assert.equal(deriveAgentSnapshots(args)[0].tokensPerSecond, undefined)
})

test('restoreHistoryAttachments preserves image bytes and UTF-8 text content', () => {
  const restored = restoreHistoryAttachments([
    { name: 'Image', image: 'data:image/png;base64,iVBORw0KGgo=' },
    { name: 'notes.txt', text: '你好, Lune' },
  ])
  assert.deepEqual(restored[0], {
    name: 'Image.png',
    mediaType: 'image/png',
    data: 'iVBORw0KGgo=',
    size: 8,
  })
  assert.equal(restored[1].name, 'notes.txt')
  assert.equal(restored[1].mediaType, 'text/plain')
  assert.equal(Buffer.from(restored[1].data, 'base64').toString('utf8'), '你好, Lune')
  assert.throws(() => restoreHistoryAttachments([{ name: 'archive.zip' }]), /saved attachment data is unavailable/)
})

test('answer follows until its first visible row, even on a large jump or resize', () => {
  const reading = new AnswerScroll()
  assert.equal(reading.target(112, 330, 0), 112)
  assert.equal(reading.target(330, 330, 112), 330)
  assert.equal(reading.held, false)
  assert.equal(reading.target(9000, 330, 330), 330)
  assert.equal(reading.held, true)
  reading.scrolled(330, 345, 330) // programmatic scroll near the bottom
  assert.equal(reading.target(9100, 330, 330), 330)
  reading.commit('1-assistant')
  assert.equal(reading.target(8500, 220, 330), 220)
  reading.nextSegment()
  assert.equal(reading.anchor, '1-assistant')
  assert.equal(reading.target(13000, 220, 220), 220)
  reading.reset()
  assert.equal(reading.target(13000, undefined, 0), 13000)
})

test('manual reading survives a layout change and only reaching the bottom opts out', () => {
  const reading = new AnswerScroll()
  reading.target(1000, 300, 200)
  reading.manual = true
  reading.scrolled(650, 1000, 300)
  reading.commit('2-assistant')
  assert.equal(reading.target(1300, 100, 650), 450)
  reading.scrolled(1290, 1300, 100)
  assert.equal(reading.manual, true)
  reading.scrolled(1300, 1300, 100)
  assert.equal(reading.manual, false)
  assert.equal(reading.anchor, '')
  assert.equal(reading.target(1500, undefined, 1300), 1500)
  reading.nextSegment()
  assert.equal(reading.anchor, 'live')
})

test('new task arriving before history refresh keeps the completed answer visible', () => {
  const reading = new AnswerScroll()
  reading.target(1200, 25, 0)
  reading.commit('2-assistant')
  reading.nextSegment()
  assert.equal(reading.target(3200, undefined, 25), 25)
  assert.equal(reading.anchor, '2-assistant')
  reading.commit('4-assistant')
  assert.equal(reading.anchor, '2-assistant')
})

test('a lead tool ends narration and releases the hold for the next answer', () => {
  const stream = new StreamStore()
  const reading = new AnswerScroll()
  stream.appendText('Inspecting the files.')
  reading.target(1400, 105, 0)
  reading.nextSegment()
  stream.endTextSegment()
  stream.endTextSegment()
  assert.equal(reading.target(1500, undefined, 105), 1500)
  stream.appendText('Final answer')
  assert.equal(stream.getSnapshot().narration, 'Inspecting the files.')
  assert.equal(stream.getSnapshot().text, 'Final answer')
  assert.equal(reading.target(3400, 1700, 1500), 1700)
  stream.clear()
  assert.equal(stream.getSnapshot().narration, '')
})

test('a committed tool preamble leaves the current reply intact', () => {
  const stream = new StreamStore()
  stream.frame('first', 1, 'checking')
  stream.endTextSegment()
  stream.frame('second', 1, 'checking')
  stream.endTextSegment()
  stream.frame('third', 1, 'result')
  stream.dropCommitted(new Set(['first']))
  assert.equal(stream.getSnapshot().narration, 'checking')
  stream.dropCommitted(new Set(['second']))
  assert.equal(stream.getSnapshot().narration, '')
  assert.equal(stream.getSnapshot().text, 'result')
})

test('draft snapshot, duplicate delivery and sequence gaps converge by stream identity', () => {
  const s = new StreamStore()
  const draft = { executionId: 'exec', taskId: 'task', id: 'request:1', sequence: 2, text: 'AB' }
  s.restore(draft)
  assert.equal(s.frame(draft.id, 2, 'B'), true)
  assert.equal(s.frame(draft.id, 4, 'D'), false)
  assert.equal(s.getSnapshot().text, 'AB')
  s.restore({ ...draft, sequence: 4, text: 'ABCD' })
  assert.equal(s.frame(draft.id, 5, 'E'), true)
  s.restore(draft)
  assert.equal(s.getSnapshot().text, 'ABCDE')
  assert.equal(s.frame('request:2', 1, 'new attempt'), true)
  assert.equal(s.getSnapshot().text, 'new attempt')
  s.dropCommitted(new Set(['request:1']))
  assert.equal(s.getSnapshot().text, 'new attempt')
  s.dropCommitted(new Set(['request:2']))
  assert.equal(s.getSnapshot().text, '')
})

import { buildTimeline, projectTimeline, timelineMessages, toolFailed } from '../src/renderer/harness-types.ts'
import { loadSessionView, runtimeHasPendingWork, SessionSubscription } from '../src/renderer/session-subscription.ts'

test('live and replayed command failures agree even when transport succeeded', () => {
  for (const [status, exit, failed] of [
    ['succeeded', 0, false], ['running', undefined, false], ['failed', undefined, true],
    ['timed_out', undefined, true], ['interrupted', undefined, true], ['cancelled', undefined, true],
    [undefined, 7, true],
  ]) {
    const kind = failed ? 'failed' : 'succeeded'
    assert.equal(toolFailed({ kind: 'tool_finished', tool: {outcome: kind}, commandStatus: status, commandExitCode: exit }), failed)
    const output = 'clipped'
    const [round] = buildTimeline([
      { id: 'a', item: { type: 'function_call', call_id: 'same', name: 'command' } },
      { id: 'b', callEntryId: 'a', outcome: {kind, commandStatus: status, exitCode: exit}, item: { type: 'function_call_output', call_id: 'same', output } },
      { id: 'c', item: { type: 'function_call', call_id: 'same', name: 'read_file' } },
      { id: 'd', callEntryId: 'c', item: { type: 'function_call_output', call_id: 'same', output } },
    ])
    assert.equal(Boolean(round.calls[0].failed), failed)
    assert.equal(round.calls[0].exitCode, exit)
    assert.equal(round.calls[1].failed, undefined)
  }
  assert.equal(toolFailed({ kind: 'tool_finished', tool: { canceled: true } }), true)
})

function fakeSession(load, onEvent, commandsChanged = () => {}) {
  const ids = [], statuses = [], events = [], views = [], removed = []
  const client = { request: async (method, params) => {
    if (method === 'runtime.subscribe') ids.push(params.subscriptionId)
    else if (method === 'runtime.unsubscribe') removed.push(params.subscriptionId)
    else if (method === 'session.view') return load(params)
    else assert.fail(method)
  } }
  const sub = new SessionSubscription(client, 'one', {
    commandsChanged,
    status: status => statuses.push(status),
    view: view => views.push(view),
    event: event => {
      events.push(event)
      onEvent?.(event, sub)
    },
  })
  return { sub, ids, statuses, views, events, removed }
}
const settle = () => new Promise(resolve => setImmediate(resolve))
const fixtureView = { session: { id: 'one' }, state: { task: { status: 'idle' } }, revision: 'v', entries: [], cursor: 5, done: true, nextOffset: 0, replaceFrom: 0 }

test('occupied session shows only committed pages until a fresh subscription succeeds', async t => {
  const joins = [], views = [], statuses = [], pages = []
  const client = { request: async (method, params) => {
    if (method === 'runtime.subscribe') {
      joins.push(params)
      if (joins.length === 1) throw Object.assign(new Error('busy'), { code: 'session_in_use' })
    } else if (method === 'session.view') {
      if (!params.committedOnly) return fixtureView
      pages.push(params)
      const offset = params.offset ?? 0
      return { ...fixtureView, entries: [{ id: String(offset) }], nextOffset: offset + 1, done: offset === 1 }
    } else if (method !== 'runtime.unsubscribe') assert.fail(method)
  } }
  const sub = new SessionSubscription(client, 'one', {
    status: status => statuses.push(status), view: view => views.push(view),
    commandsChanged: () => assert.fail('unexpected command change'), event: () => assert.fail('stale event'),
  })
  t.after(() => sub.close())
  sub.start()
  await settle()
  assert.equal(statuses.at(-1), 'occupied')
  assert.equal(pages.length, 2)
  assert.ok(pages.every(page => !page.subscriptionId && page.sessionId === 'one'))
  assert.equal(pages[1].revision, 'v')
  assert.deepEqual(views[0].entries, [{ id: '0' }, { id: '1' }])
  sub.receive(joins[0].subscriptionId, { kind: 'command_started', cursor: 7 })
  sub.start()
  await settle()
  assert.equal(joins[1].fromNow, true)
  sub.receive(joins[1].subscriptionId, { kind: 'runtime_replay_complete' })
  await settle()
  assert.equal(statuses.at(-1), 'ready')
})

test('a newer timeline cursor cannot hide a separate command change', async t => {
  let changes = 0
  const { sub, ids, events } = fakeSession(() => fixtureView, undefined, () => changes++)
  t.after(() => sub.close())
  sub.start()
  await settle()
  sub.receive(ids[0], { kind: 'runtime_replay_complete' })
  sub.receive(ids[0], { kind: 'command_finished', cursor: 4 })
  sub.receive('obsolete', { kind: 'command_started', cursor: 6 })
  sub.receive(ids[0], { kind: 'usage', cursor: 5 })
  assert.equal(changes, 1)
  assert.deepEqual(events, [])
})

test('subscription drops stale frames, coalesces refreshes and recovers once per failure', async t => {
  t.mock.timers.enable({ apis: ['setTimeout'] })
  let release, loads = 0
  const { sub, ids, statuses, views, events, removed } = fakeSession(() => {
    loads++
    if (loads === 1) return new Promise(resolve => { release = resolve })
    return { ...fixtureView, cursor: 8 }
  })
  t.after(() => sub.close())
  sub.start()
  await settle()
  const first = ids[0]
  sub.receive(first, { kind: 'usage', cursor: 5 })
  sub.receive(first, { kind: 'usage', cursor: 6 })
  sub.receive(first, { kind: 'runtime_replay_complete' })
  release(fixtureView)
  await settle()
  assert.deepEqual(events.map(e => e.cursor), [6])
  assert.equal(statuses.at(-1), 'ready')
  await Promise.all([sub.refresh(), sub.refresh(), sub.refresh()])
  assert.equal(loads, 3)
  sub.receive(first, { kind: 'runtime_stream_failed' })
  sub.receive(first, { kind: 'runtime_stream_failed' })
  assert.deepEqual(removed, [first])
  t.mock.timers.tick(250)
  await settle()
  assert.equal(ids.length, 2)
  sub.receive(first, { kind: 'usage', cursor: 10 })
  sub.receive(ids[1], { kind: 'runtime_replay_complete' })
  assert.equal(events.length, 1)
  assert.equal(views.length, 4)
  assert.equal(statuses.at(-1), 'ready')
})

test('a failed stream cannot retry indefinitely or publish a late snapshot', async t => {
  t.mock.timers.enable({ apis: ['setTimeout'] })
  let release
  const { sub, ids, views, statuses } = fakeSession(() => new Promise(resolve => { release = resolve }))
  sub.start()
  await settle()
  for (const delay of [250, 500, 1000, 10000]) {
    sub.receive(ids.at(-1), { kind: 'runtime_stream_failed' })
    release(fixtureView)
    t.mock.timers.tick(delay)
    await settle()
  }
  assert.equal(ids.length, 4)
  assert.equal(views.length, 0)
  assert.equal(statuses.at(-1), 'lost')
  sub.start()
  await settle()
  assert.equal(ids.length, 5)
  sub.close()
  release(fixtureView)
  await settle()
  assert.equal(views.length, 0)
})

test('two overtaken snapshots buffer further events until the missing approval is visible', async t => {
  const reads = []
  const { sub, ids, statuses, views, events } = fakeSession(
    () => new Promise(resolve => reads.push(resolve)),
    (event, current) => { if (event.kind === 'approval_required') void current.refresh() },
  )
  t.after(() => sub.close())
  sub.start()
  await settle()
  const emit = (kind, cursor) => sub.receive(ids[0], { kind, cursor })
  emit('runtime_replay_complete')
  reads[0](fixtureView)
  await settle()
  emit('approval_required', 6)
  const pending = [{ kind: 'approval', approval: { id: 'request' } }]
  for (const cursor of [6, 7]) {
    emit('usage', cursor + 1)
    reads.at(-1)({ ...fixtureView, cursor, pending })
    await settle()
  }
  assert.equal(sub.ready, false)
  assert.equal(statuses.at(-1), 'syncing')
  assert.equal(reads.length, 4)
  emit('usage', 9)
  emit('usage', 10)
  emit('usage', 10)
  emit('model_stream', 0)
  assert.equal(events.length, 3)
  reads.at(-1)({ ...fixtureView, cursor: 9, pending })
  await settle()
  assert.deepEqual(views.map(v => v.cursor), [5, 9])
  assert.deepEqual(views.at(-1).pending, pending)
  assert.deepEqual(events.map(e => e.cursor), [6, 7, 8, 10, 0])
  assert.equal(sub.ready, true)
  assert.equal(ids.length, 1)
})

test('a buffered approval cancellation must refresh pending state before controls unlock', async t => {
  const reads = []
  const { sub, ids, statuses, views } = fakeSession(
    () => new Promise(resolve => reads.push(resolve)),
    (event, current) => { if (event.kind === 'approval_cancelled') void current.refresh() },
  )
  t.after(() => sub.close())
  sub.start()
  await settle()
  sub.receive(ids[0], { kind: 'runtime_replay_complete' })
  sub.receive(ids[0], { kind: 'approval_cancelled', cursor: 6 })
  reads[0]({ ...fixtureView, pending: [{ kind: 'approval' }] })
  await settle()
  assert.equal(sub.ready, false)
  assert.equal(statuses.at(-1), 'syncing')
  reads[1]({ ...fixtureView, cursor: 6, pending: [] })
  await settle()
  assert.deepEqual(views.at(-1).pending, [])
  assert.equal(sub.ready, true)
})

test('a regressing snapshot during catch-up uses bounded retries without discarding the cursor', async t => {
  t.mock.timers.enable({ apis: ['setTimeout'] })
  let loads = 0
  const { sub, ids, statuses, views } = fakeSession(() => {
    loads++
    return fixtureView
  })
  t.after(() => sub.close())
  sub.start()
  await settle()
  sub.receive(ids[0], { kind: 'runtime_replay_complete' })
  sub.receive(ids[0], { kind: 'approval_required', cursor: 6 })
  await sub.refresh()
  for (const delay of [250, 500, 1000]) {
    t.mock.timers.tick(delay)
    sub.receive(ids.at(-1), { kind: 'runtime_replay_complete' })
    await settle()
  }
  assert.equal(ids.length, 4)
  assert.equal(loads, 7)
  assert.equal(statuses.at(-1), 'lost')
  assert.equal(views.length, 1)
})

test('repeated backlog overflows retire the subscription without publishing a partial view', async t => {
  t.mock.timers.enable({ apis: ['setTimeout'] })
  let loads = 0
  let release
  const { sub, ids, views, removed } = fakeSession(() => {
    loads++
    return new Promise(resolve => { release = resolve })
  })
  t.after(() => sub.close())
  sub.start()
  await settle()
  for (let i = 0; i < 3; i++) {
    for (let cursor = 1; cursor <= 2050; cursor++) sub.receive(ids[0], { kind: 'usage', cursor })
    release(fixtureView)
    await settle()
  }
  assert.equal(loads, 3)
  assert.deepEqual(removed, [ids[0]])
  assert.deepEqual(views, [])
  assert.equal(sub.ready, false)
})

test('startup backlog overflow takes another snapshot before publishing', async t => {
  let release, loads = 0
  const { sub, ids, views, events } = fakeSession(() => ++loads === 1
    ? new Promise(resolve => { release = resolve }) : { ...fixtureView, cursor: 4096 })
  t.after(() => sub.close())
  sub.start()
  await settle()
  for (let cursor = 1; cursor <= 4096; cursor++) sub.receive(ids[0], { kind: 'usage', cursor })
  release(fixtureView)
  await settle()
  assert.equal(loads, 2)
  assert.deepEqual(views.map(v => v.cursor), [4096])
  assert.equal(events.length, 0)
})

test('a refresh cannot overwrite a newer event, and closing cancels a scheduled retry', async t => {
  t.mock.timers.enable({ apis: ['setTimeout'] })
  let release, loads = 0
  const { sub, ids, views, statuses } = fakeSession(() => {
    if (++loads === 2) return new Promise(resolve => { release = resolve })
    return { ...fixtureView, cursor: loads === 1 ? 5 : 8 }
  })
  sub.start()
  await settle()
  assert.equal(statuses.at(-1), 'syncing')
  sub.receive(ids[0], { kind: 'runtime_replay_complete' })
  const refresh = sub.refresh()
  sub.receive(ids[0], { kind: 'usage', cursor: 7 })
  release(fixtureView)
  await refresh
  assert.deepEqual(views.map(v => v.cursor), [5, 8])
  sub.receive(ids[0], { kind: 'runtime_stream_failed' })
  sub.close()
  t.mock.timers.tick(10000)
  assert.equal(ids.length, 1)
})

const msg = (id, role = 'user') => ({ id, item: { type: 'message', role, content: id } })

test('delta refresh keeps unchanged history, pages the new suffix, and can delete a tail', async () => {
  const requests = []
  const responses = [
    { entries: [msg('a')], nextOffset: 1 },
    { replaceFrom: 1, nextOffset: 1, cursor: 6, pending: [{ kind: 'approval' }] },
    { replaceFrom: 1, entries: [msg('b')], revision: 'v2', nextOffset: 2, done: false },
    { entries: [msg('c')], revision: 'v2', nextOffset: 3 },
    { replaceFrom: 1, nextOffset: 1, revision: 'v3' },
    { entries: [msg('reset')], nextOffset: 1 },
  ]
  const { sub, ids, views } = fakeSession(params => {
    requests.push(params)
    return { ...fixtureView, cursor: 6, ...responses.shift() }
  })
  sub.start()
  await settle()
  sub.receive(ids[0], { kind: 'runtime_replay_complete' })
  for (let i = 0; i < 3; i++) await sub.refresh()
  assert.equal(views[0].entries, views[1].entries)
  assert.equal(views[1].pending[0].kind, 'approval')
  assert.deepEqual(views[2].entries.map(e => e.id), ['a', 'b', 'c'])
  assert.equal(views[2].entries[0], views[0].entries[0])
  assert.deepEqual(views[3].entries.map(e => e.id), ['a'])
  assert.equal(requests[1].baseRevision, 'v')
  assert.equal(requests[3].baseRevision, undefined)
  assert.equal(requests[3].revision, 'v2')
  assert.equal(requests[3].offset, 2)
  assert.equal(requests[4].baseRevision, 'v2')
  assert.ok(requests.every(p => p.subscriptionId === ids[0]))
  sub.start()
  await settle()
  assert.equal(requests[5].baseRevision, 'v3')
  assert.equal(views.at(-1).entries[0].id, 'reset')
  sub.close()
})

test('byte-bounded pages can contain more entries than the JavaScript argument limit', async () => {
  const many = Array.from({ length: 150000 }, (_, id) => ({ id: String(id), item: null }))
  const client = { request: async (_, params) => params.offset
    ? { ...fixtureView, entries: many, nextOffset: many.length + 1 }
    : { ...fixtureView, entries: [msg('first')], nextOffset: 1, done: false } }
  const view = await loadSessionView(client, 'one')
  assert.equal(view.entries.length, many.length + 1)
  assert.equal(view.entries[0].id, 'first')
  assert.equal(view.entries.at(-1), many.at(-1))
})

test('a changing revision discards partial pages, invalid offsets never publish', async () => {
  const requests = []
  const client = { request: async (_, params) => {
    requests.push(params)
    if (requests.length === 1) return { ...fixtureView, revision: 'v2', entries: [msg('x')], nextOffset: 2, replaceFrom: 1, done: false }
    if (requests.length === 2) throw new Error('session view changed while loading')
    return { ...fixtureView, revision: 'v3', entries: [msg('new')], nextOffset: 1 }
  } }
  const base = { ...fixtureView, entries: [msg('a')] }
  const current = await loadSessionView(client, 'one', { id: 's', base })
  assert.equal(requests[0].baseRevision, 'v')
  assert.equal(requests[2].baseRevision, undefined)
  assert.deepEqual(current.entries.map(e => e.id), ['new'])
  assert.deepEqual(base.entries.map(e => e.id), ['a'])
  for (const invalid of [{ replaceFrom: 2 }, { nextOffset: 2 }, { done: false }]) {
    await assert.rejects(loadSessionView({ request: async () => ({ ...fixtureView, ...invalid }) }, 'one'), /Invalid session view/)
  }
})

test('incremental rendering preserves earlier turns and recomputes linked calls like a fresh build', () => {
  const call = { id: 'call', item: { type: 'function_call', call_id: 'call', name: 'read' } }
  const result = { id: 'output', callEntryId: 'call', item: { type: 'function_call_output', call_id: 'call', output: 'ok' } }
  const raw = [msg('a'), msg('b', 'assistant'), msg('c'), call]
  const initial = projectTimeline(raw, 0)
  assert.equal(projectTimeline(raw, raw.length, initial), initial)
  const appended = projectTimeline([...raw, result], raw.length, initial)
  assert.deepEqual(appended.entries, buildTimeline([...raw, result]))
  assert.deepEqual(appended.messages, timelineMessages(appended.entries))
  assert.equal(appended.entries[0], initial.entries[0])
  assert.equal(appended.messages[0], initial.messages[0])
  assert.equal(appended.messages.at(-1), initial.messages.at(-1))
  assert.equal(initial.entries.at(-1).calls[0].output, undefined)
  assert.equal(appended.entries.at(-1).calls[0].output, 'ok')
  const hidden = msg('[Lune runtime context]\ninternal')
  const rewritten = [...raw.slice(0, 3), call, hidden, { ...call, id: 'second' }]
  const next = projectTimeline(rewritten, 4, appended)
  assert.deepEqual(next.entries, buildTimeline(rewritten))
  assert.deepEqual(projectTimeline([], 0, next).entries, [])
  assert.deepEqual(projectTimeline(raw.slice(0, 2), 2, next).entries, initial.entries.slice(0, 2))
})


test('a missing replay marker cannot leave a session syncing forever', async t => {
  t.mock.timers.enable({ apis: ['setTimeout'] })
  const { sub, ids, statuses, removed } = fakeSession(() => fixtureView)
  t.after(() => sub.close())
  sub.start()
  await settle()
  assert.equal(sub.ready, false)
  t.mock.timers.tick(30000)
  assert.deepEqual(removed, [ids[0]])
  t.mock.timers.tick(250)
  await settle()
  sub.receive(ids[1], { kind: 'runtime_replay_complete' })
  t.mock.timers.tick(30000)
  assert.equal(sub.ready, true)
  assert.equal(statuses.at(-1), 'ready')
  assert.equal(removed.length, 1)
})

test('reattach resumes a fully installed view and its durable event cursor', async t => {
  const joins = [], reads = [], views = []
  const client = { request: async (method, params) => {
    if (method === 'runtime.subscribe') joins.push(params)
    if (method !== 'session.view') return
    reads.push(params)
    if (reads.length === 1) return { ...fixtureView, entries: [msg('first')], nextOffset: 1 }
    return { ...fixtureView, cursor: 7, revision: 'v2', entries: [msg('second')], replaceFrom: 1, nextOffset: 2 }
  } }
  const sub = new SessionSubscription(client, 'one', {
    commandsChanged() {}, status() {}, event() {}, view: view => views.push(view),
  })
  t.after(() => sub.close())
  sub.start()
  await settle()
  sub.receive(joins[0].subscriptionId, { kind: 'runtime_replay_complete' })
  sub.start()
  await settle()
  assert.equal(joins[1].afterCursor, 5)
  assert.equal(joins[1].fromNow, undefined)
  assert.equal(reads[1].baseRevision, 'v')
  assert.deepEqual(views[1].entries.map(e => e.id), ['first', 'second'])
  sub.receive(joins[1].subscriptionId, { kind: 'runtime_replay_complete' })
  assert.equal(sub.ready, true)
})

test('draft ownership survives reconnects but not session deletion', () => {
  const drafts = new SessionDrafts()
  const local = { mode: 'loopback', url: 'ws://127.0.0.1/v1/runtime' }
  const key = draftScope(local, '')
  const a = drafts.forSession(key, 'same')
  a.setText('original')
  const remote = draftScope({ mode: 'remote', url: 'wss://example.invalid' }, '')
  for (const other of [drafts.forSession(key, 'other'), drafts.forSession(remote, 'same'), drafts.forSession(draftScope(local, 'other'), 'same')]) {
    assert.equal(other.snapshot().text, '')
  }
  assert.equal(drafts.forSession(draftScope({ ...local }, ''), 'same'), a)
  drafts.forget(key, 'same')
  a.setText('late result')
  assert.equal(drafts.forSession(key, 'same').snapshot().text, '')
})

test('a missing cache counter differs from zero and cannot dilute the session rate', () => {
  const runtime = { task: {}, queue: [] }
  const start = { id: 'test', settings: {} }
  const known = applyUsageEvent(start, projectedUsage(1, 100, 0, 0, 100, {
    kind: 'usage', usage: { input_tokens: 100, input_tokens_details: { cached_tokens: 0, cache_reported: true } },
  }))
  assert.equal(deriveSessionUsageMetrics({ session: known, runtime }).cachePct, 0)
  assert.equal(formatCachedInput(0, 0), '0 (0%)')
  const mixed = applyUsageEvent(known, projectedUsage(2, 600, 0, 0, 100, { kind: 'usage', usage: { input_tokens: 500 } }))
  const stats = deriveSessionUsageMetrics({ session: mixed, runtime })
  assert.equal(stats.input, 600)
  assert.equal(stats.cachePct, null)
  assert.equal(formatCachedInput(stats.cached, stats.cachePct), '—')
  const missing = applyUsageEvent(mixed, projectedUsage(3, 600, 0, 0, 100, { kind: 'usage', usage: {} }))
  assert.equal(deriveSessionUsageMetrics({ session: missing, runtime }).usedContext, 500)
})

test('host outcome survives clipped output and overrides apparent exit evidence', () => {
  for (const kind of ['failed', 'cancelled', 'skipped', 'resolved', 'succeeded']) {
    const [round] = buildTimeline([
      {id: 'a', item: {type: 'function_call', call_id: 'x', name: 'command'}},
      {id: 'b', callEntryId: 'a', outcome: {kind}, item: {type: 'function_call_output', call_id: 'x', output: '{"command":{"exit_code":17}}'}},
    ])
    assert.equal(round.calls[0].outcome, kind)
    assert.equal(round.calls[0].exitCode, undefined)
    assert.equal(round.calls[0].failed, ['failed', 'cancelled'].includes(kind))
  }
})

test('session and agent totals use the committed provider total, never a partial request suffix', () => {
  const runtime = {task: {status:'idle'}, queue: []}
  const totals = {requests: 351, measured:351, input:100, output:20, total:140, cached:0, reasoning:0}
  const record = {request:351, agent_id:'lead/sub', usage:{input_tokens:10, output_tokens:20,total_tokens:30}}
  const session = {settings:{},sessionUsage:totals,agentUsage:{lead:totals,'lead/sub':{...totals,input:0,output:0,total:85}},usageRequests:[record]}
  assert.equal(deriveSessionUsageMetrics({session,runtime}).total,140)
  const agents=deriveAgentSnapshots({session,runtime,timeline:[],liveAgents:[],models:[],taskIsRunning:false})
  assert.equal(agents[0].totalTokens,140)
  assert.equal(agents.find(a=>a.id==='lead/sub').totalTokens,85)
})

test('workflow submission retains a lost acknowledgement, isolates sources and allows an explicit rerun', async () => {
  const drafts = new SessionDrafts()
  const submit = (source, send) => drafts.submit('ws', source, 'plan', 'execution', 'new_context', send)
  let lost
  await assert.rejects(submit('one', async id => { lost = id; throw new Error('connection lost') }))
  assert.ok(lost)
  assert.notEqual(await submit('two', async id => id), lost)
  assert.equal(await submit('one', async id => id), lost)
  assert.notEqual(await submit('one', async id => id), lost)
})

test('submission recovery stores identities only and never resends requests', async () => {
  const values = new Map()
  const storage = {
    key: i => [...values.keys()][i],
    get length() { return values.size },
    getItem: k => values.get(k),
    setItem: (k, v) => values.set(k, v),
    removeItem: k => values.delete(k),
  }
  const prefix = await recoveryScope({ mode: 'remote', url: 'wss://one.invalid/runtime?private', token: 'fixture' }, 'w')
  assert.notEqual(prefix, await recoveryScope({ mode: 'remote', url: 'wss://two.invalid/runtime' }, 'w'))
  assert.notEqual(prefix, await recoveryScope({ mode: 'remote', url: 'wss://one.invalid/runtime' }, 'b'))
  assert.equal(prefix, await recoveryScope({ mode: 'remote', url: 'wss://one.invalid/runtime' }, 'w'))
  const lookups = []
  let status = 'unknown'
  const client = { request: async (method, params) => {
    assert.equal(method, 'turn.lookupSubmission')
    lookups.push(params)
    return { status, sessionId: ['0', '1', '4'].includes(params.submissionId) ? 'src' : 'target', executionId: 'exec', report: 'not for display' }
  } }
  const create = () => new SubmissionRecovery(client, prefix, () => {}, storage)
  const first = create()
  const actions = ['turn.submit', 'turn.replaceHistory', 'review.start', 'diagnosis.start', 'analysis.apply', 'turn.implementPlan']
  await Promise.all(actions.map((a, i) => assert.rejects(first.track('src', a, String(i), async () => {
    throw new Error('lost ack')
  }))))
  assert.equal(values.size, actions.length)
  for (const entry of values.values()) assert.deepEqual(Object.keys(JSON.parse(entry)).sort(), ['action','id','source'])
  const other = create()
  await other.scan()
  assert.equal(other.snapshot().length, actions.length)
  assert.ok(other.snapshot().every(item => item.status === 'unknown'))
  status = 'accepted'
  await other.scan()
  assert.equal(values.size, 0)
  assert.ok(other.snapshot().every(item => item.status === 'accepted' && item.sessionId === (['turn.submit', 'turn.replaceHistory', 'analysis.apply'].includes(item.action) ? 'src' : 'target') && !('report' in item)))
  assert.ok(lookups.every(p => Object.keys(p).length === 2 && p.sourceSessionId === 'src'))
  storage.setItem = () => { throw new Error('quota') }
  let calls = 0
  await assert.rejects(first.track('src', 'turn.submit', 'new', async () => { calls++ }), /Nothing was sent/)
  assert.equal(calls, 0)
  assert.equal(first.storageUnavailable, true)
})

test('a late lookup cannot undo confirmation from a retry', async () => {
  let resolve
  const storage = { setItem() {}, removeItem() {} }
  const client = { request: () => new Promise(done => { resolve = done }) }
  const recovery = new SubmissionRecovery(client, 'scope', () => {}, storage)
  const pending = recovery.check({ id: 'one', source: 's', action: 'turn.submit' })
  await recovery.track('s', 'turn.submit', 'one', async () => ({ executionId: 'confirmed' }))
  resolve({ status: 'unknown' })
  await pending
  assert.deepEqual(recovery.snapshot(), [])
})

test('role budgets are independent of prior requests and the single model', () => {
  const session = { settings: { contextWindow: 1000000, maxOutputTokens: 32000 },
    usageRequests: [{ purpose: 'main', agent_id: 'lead', context_window: 1000000, model_profile: 'old', usage: { input_tokens: 50 } }] }
  const modelOption = { profile: 'new', contextWindow: 272000, maxOutputTokens: 16000 }
  const read = (role, task = {}) => deriveSessionUsageMetrics({ session, role, runtime: { task }, modelOption })
  assert.equal(read({}).contextWindow, 272000)
  assert.equal(read({}).outputLimit, 16000)
  assert.equal(read({ max_output_tokens: 2048 }).outputLimit, 2048)
  assert.equal(read({}, { contextWindow: 32000 }).contextWindow, 32000)
  assert.equal(read(undefined).outputLimit, 32000)
})

test('reopening a compacted session keeps its estimate until a new main measurement', () => {
  const runtime = { task: {}, queue: [] }
  let session = { settings: {}, contextEstimate: 26401, sessionUsage: { requests: 2 }, usageRequests: [
    { request: 1, agent_id: 'lead', purpose: 'main', usage: { input_tokens: 115722 } },
    { request: 2, agent_id: 'lead', purpose: 'compaction', usage: { input_tokens: 91796 } },
  ] }
  const used = () => deriveSessionUsageMetrics({ session, runtime }).usedContext
  assert.equal(used(), 26401)
  session = applyUsageEvent(session, projectedUsage(3, 210000, 900, 0, 0, { agentId: 'worker', usagePurpose: 'subagent', usage: { input_tokens: 1000 } }))
  assert.equal(used(), 26401)
  session = applyUsageEvent(session, projectedUsage(4, 239517, 1100, 0, 0, { agentId: 'lead', usagePurpose: 'main', usage: { input_tokens: 29517 } }))
  assert.equal(used(), 29517)
})

test('a mismatched acknowledgement cannot consume a draft for another session', async () => {
  let removed = 0
  const storage = { setItem() {}, removeItem() { removed++ } }
  const client = { request: async () => ({ status: 'accepted', sessionId: 'other', executionId: 'exec' }) }
  const recovery = new SubmissionRecovery(client, 'scope', () => { throw new Error('unexpected acknowledgement') }, storage)
  await assert.rejects(recovery.track('s', 'turn.submit', 'id', async () => ({})), /Invalid submission/)
  assert.equal(removed, 0)
  assert.equal(recovery.snapshot()[0].status, 'unknown')
})

test('view suffix pages cannot change session identity', async () => {
  const pages = [
    { ...fixtureView, session: { id: 'one' }, entries: [msg('a')], replaceFrom: 0, nextOffset: 1, done: false },
    { ...fixtureView, session: { id: 'other' }, entries: [msg('b')], nextOffset: 2, done: true },
  ]
  await assert.rejects(loadSessionView({ request: async () => pages.shift() }, 'one'), /Invalid session view page/)
})

const cases = name => JSON.parse(readFileSync(new URL('../../scripts/testdata/' + name + '.json', import.meta.url), 'utf8'))

test('shared submission response contract', async () => {
  for (const { action, source, reply, accepted } of cases('submission-receipts')) {
    let sends = 0, removed = 0, lookups = 0
    const storage = { setItem() {}, removeItem() { removed++ } }
    const recovery = new SubmissionRecovery({ request: async () => { lookups++; return { status: 'unknown' } } }, 'scope', () => {}, storage)
    const result = recovery.track(source, action, 'id', async () => { sends++; return reply })
    if (accepted) assert.deepEqual(await result, reply)
    else await assert.rejects(result, /Invalid submission/, action)
    assert.equal(sends, 1)
    assert.equal(removed, Number(accepted))
    assert.equal(lookups, Number(!accepted))
  }
})

test('shared runtime state contract', () => {
  for (const state of cases('runtime-state')) assert.equal(runtimeHasPendingWork(state), state.pending, state.name)
})

test('a draft review without a source looks up the original workspace receipt', async () => {
  const ref = { id: 'draft', source: '', action: 'review.start' }
  const store = { length: 1, key: () => 'scope:draft', getItem: () => JSON.stringify(ref), removeItem() {} }
  const seen = []
  const recovery = new SubmissionRecovery({ request: async (method, p) => {
    seen.push([method, p])
    return { status: 'accepted', sessionId: 'report', executionId: 'e' }
  } }, 'scope:', () => {}, store)
  await recovery.scan()
  assert.deepEqual(seen, [['turn.lookupSubmission', { fromDraft: true, submissionId: 'draft' }]])
  assert.equal(recovery.snapshot()[0].status, 'accepted')
})

test('live submissions and failed storage retries do not replace unsettled identity', async () => {
  const ref = { id: 'one', source: 's', action: 'turn.submit' }
  const store = { setItem() {}, removeItem() {} }
  const recovery = new SubmissionRecovery({ request: async () => ({ status: 'unknown' }) }, 'scope:', () => {}, store)
  let release, sent = 0
  const submit = () => recovery.track(ref.source, ref.action, ref.id, () => {
    sent++
    return new Promise((_, reject) => { release = reject })
  })
  const first = submit()
  await assert.rejects(submit(), /already in progress/)
  release(new Error('disconnected'))
  await assert.rejects(first, /disconnected/)
  await settle()
  store.setItem = () => { throw new Error('no space') }
  await assert.rejects(submit(), /Nothing was sent/)
  assert.equal(sent, 1)
  assert.deepEqual(recovery.snapshot(), [{ ...ref, status: 'unknown' }])
})
