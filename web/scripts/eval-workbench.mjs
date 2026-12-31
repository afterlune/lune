import { strict as assert } from 'node:assert'
import { randomBytes } from 'node:crypto'
import { setTimeout as delay } from 'node:timers/promises'

async function until(condition, name) {
  const deadline = Date.now() + 8000
  while (Date.now() < deadline) {
    if (await condition()) return
    await delay(25)
  }
  throw new Error(`Timed out waiting for ${name}`)
}

// Drive the built renderer through its real pairing and WebSocket transports.
// Only the RPC peer and the timing of two callbacks are controlled here.
export async function exerciseWorkbench(browser, serveAssets) {
  const page = await browser.newPage({ viewport: { width: 1640, height: 1000 } })
  page.setDefaultTimeout(8000)
  const origin = 'http://127.0.0.1:23000'
  const credential = Array.from(randomBytes(34), b => 'ABCDEFGHIJKLMNOPQRSTUVWXYZ234567'[b % 32]).join('')
  const id = w => w.repeat(32)
  const items = ['A', 'B'].map(w => ({ id: id(w), path: '/fixture/' + w, name: 'ws ' + w, lastSessionId: w + '-1' }))
  const session = name => ({ id: name, title: 'conversation ' + name, settings: { modelProfile: 'test', permissionMode: 'workspace' } })
  const sessions = { A: [session('A-1'), session('A-2')], B: [session('B-1'), session('B-2')] }
  const sockets = {}
  const subscriptions = []
  const submissions = []
  let held
  const lookups = []
  const writes = []
  let acknowledgeModel
  const edits = []
  const errors = []
  let reject
  let queued
  let draft
  let delayedLog
  let failedList = false, retriedList = false, retryReads = 0
  const logReads = [], controls = []
  let extraQueued = false
  page.on('pageerror', error => errors.push(error.message))
  await serveAssets(page, origin)
  await page.route(origin + '/_lune/**', route => {
    const action = new URL(route.request().url()).pathname.slice(7)
    const json = action === 'pair' ? { token: credential } : action === 'workspaces' ? { initial: id('A'), items } : {}
    return route.fulfill({ json })
  })
  const terminals = []
  let typed = ''
  await page.routeWebSocket(/\/terminal\?/, socket => {
    terminals.push(socket)
    socket.onMessage(data => {
      if (typeof data === 'string') return
      typed += data.toString()
      socket.send(data)
    })
  })
  await page.routeWebSocket('**/runtime', socket => {
    const w = socket.url().split('/workspaces/')[1][0]
    sockets[w] = socket
    socket.onMessage(raw => {
      const { id, method, params: p } = JSON.parse(raw)
      const find = () => sessions[w].find(item => item.id === p.sessionId)
      const send = value => socket.send(JSON.stringify({ jsonrpc: '2.0', id, ...value }))
      let result = {}
      switch (method) {
        case 'runtime.hello':
          result = { protocolVersion: '1', workspaceKey: w, capabilities: ['turn.lookupSubmission', 'permission.manage', 'session.permission', 'turn.attachments', 'turn.queuedInput', 'turn.replaceQueued', 'turn.cancelQueued', 'turn.cancelWaiting', 'turn.pause', 'turn.cancelPending', 'command.control', 'command.resolve', 'command.stopMatching'], permissionMode: 'workspace' }
          break
        case 'turn.interrupt':
        case 'turn.cancelPending':
          throw new Error('queue or pause action used destructive cancellation')
        case 'turn.cancelWaiting':
          controls.push({ method, ...p })
          if (p.executionIds.includes(queued?.executionId)) queued = undefined
          if (p.executionIds.includes('earlier')) extraQueued = false
          result = { cancelledExecutionIds: p.executionIds }
          break
        case 'turn.pause':
          controls.push({ method, ...p })
          result = { requested: true }
          break
        case 'command.resolve':
          controls.push({ method, ...p })
          result = { id: 'build', ...(p.target.includes('--cursor') ? { cursor: 0 } : {}) }
          break
        case 'command.stopMatching':
          controls.push({ method, ...p })
          result = { stopped: [], failures: [] }
          break
        case 'command.list':
          if (retryReads && !failedList) {
            failedList = true
            send({ error: { code: -32000, message: 'temporary list failure' } })
            return
          }
          if (failedList) retriedList = true
          result = ['build', 'delayed', 'other', 'scroll', 'retry'].map(name => ({
            id: name, status: name === 'retry' ? 'running' : 'succeeded', command_text: name, session_id: p.sessionId,
          }))
          break
        case 'command.read': {
          if (p.commandId === 'retry' && ++retryReads === 1) {
            send({ error: { code: -32000, message: 'temporary log failure' } })
            return
          }
          logReads.push(p)
          const command = { id: p.commandId, session_id: p.sessionId, status: 'succeeded' }
          if (p.commandId !== 'build') {
            const text = p.commandId === 'scroll' ? 'scroll line\n'.repeat(200) : p.commandId
            result = { command, output: text, cursor: 0, next_cursor: text.length, end_cursor: text.length }
            if (p.commandId === 'retry') {
              command.command_text = 'retry'
              result.truncated = true
            }
            if (p.commandId === 'delayed') {
              delayedLog = () => send({ result })
              return
            }
          } else {
            const part = p.tail ? [18, 'last'] : p.cursor === 0 ? [0, 'head'] : p.cursor === 4 ? [10, 'middle!!'] : [18, 'last']
            result = { command, output: part[1], cursor: part[0], next_cursor: part[0] + part[1].length, end_cursor: 22, gap: { from: 4, to: 10 } }
          }
          break
        }
        case 'model.list':
          result = ['test', 'alternate'].map(profile => ({ id: profile, profile, model: profile, provider: 'mock', supportsInputImages: true }))
          break
        case 'session.setSettings': {
          writes.push(p)
          const target = find()
          target.settings = { ...target.settings, ...p.settings }
          result = { updated: true, settings: target.settings }
          if (p.settings.modelProfile) {
            acknowledgeModel = () => send({ result })
            return
          }
          break
        }
        case 'session.list':
          result = sessions[w]
          break
        case 'session.get':
          result = find()
          break
        case 'session.create':
          result = session(w + '-' + (sessions[w].length + 1))
          sessions[w].unshift(result)
          break
        case 'session.view': {
          const state = p.sessionId === 'A-1'
            ? { task: { status: 'running', executionId: 'main' }, queue: [
              ...(extraQueued ? [{ queueId: 'earlier', executionId: 'earlier', status: 'queued', position: 1 }] : []),
              ...(queued ? [queued] : []),
            ] }
            : { task: { status: 'idle' }, queue: [] }
          const entries = p.sessionId === 'A-2' ? [
            { id: 'prompt', item: { type: 'message', role: 'user', content: 'Run the check' } },
            { id: 'run', item: { type: 'function_call', call_id: 'check', name: 'command', arguments: '{}' } },
            { id: 'exit', callEntryId: 'run', outcome: { kind: 'failed', commandStatus: 'failed', exitCode: 7 }, item: { type: 'function_call_output', call_id: 'check',
              output: JSON.stringify({ command: { status: 'failed', exit_code: 7 }, output: '' }) } },
          ] : []
          result = { session: find(), state, pending: [], cursor: 1, revision: 'r1', entries, replaceFrom: 0, nextOffset: entries.length, done: true }
          break
        }
        case 'runtime.subscribe':
          subscriptions.push(p.sessionId)
          result = { subscriptionId: p.subscriptionId }
          break
        case 'turn.lookupSubmission':
          lookups.push({ w, ...p })
          result = held && p.submissionId === held.submissionId
            ? { status: 'accepted', sessionId: held.sessionId, executionId: 'restored' }
            : { status: 'unknown' }
          break
        case 'turn.submit':
          submissions.push(p)
          if (p.input === 'pending fixture body') {
            held = p
            return
          }
          result = { executionId: 'e-' + id, mode: p.mode, permissionMode: 'workspace' }
          if (p.sessionId === 'A-1') {
            if (!reject) {
              reject = () => send({ error: { code: -32000, message: 'offline fixture' } })
              return
            }
            queued = { queueId: 'q', executionId: result.executionId, position: 2, status: 'queued' }
            draft = { input: 'server draft\nsecond line', attachmentNames: ['notes.md'], version: 'a'.repeat(64) }
          }
          break
        case 'turn.queuedInput':
          result = draft
          break
        case 'turn.replaceQueued':
          edits.push(p)
          if (edits.length === 2) extraQueued = true
          draft = { ...draft, input: p.input, version: 'b'.repeat(64) }
          result = { submission: { executionId: p.executionId, permissionMode: 'workspace' }, cancelledExecutionIds: [] }
          break
      }
      send({ result })
      if (method === 'runtime.subscribe') {
        socket.send(JSON.stringify({ jsonrpc: '2.0', method: 'runtime.event', params: {
          subscriptionId: p.subscriptionId, event: { kind: 'runtime_replay_complete', sessionId: p.sessionId },
        } }))
      }
    })
  })

  const composer = page.locator('.composer textarea:visible')
  const files = page.locator('.attachment-list:visible li')
  const choose = async name => {
    const previous = subscriptions.length
    const branch = page.locator(`[data-workspace-id="${id(name[0])}"]:visible`)
    const toggle = branch.locator('.workspace-chevron')
    if (await toggle.getAttribute('aria-expanded') !== 'true') await toggle.click()
    await branch.getByText('conversation ' + name, { exact: true }).click()
    await until(() => subscriptions.slice(previous).includes(name), 'switch to ' + name)
    await until(() => composer.isEnabled(), 'ready composer')
  }
  const reconnect = async (workspace, selected) => {
    const previous = subscriptions.length
    await sockets[workspace].close({ code: 1012, reason: 'fixture restart' })
    await until(() => subscriptions.slice(previous).includes(selected), 'restore ' + selected)
    await until(() => composer.isEnabled(), 'reconnected composer')
  }
  await page.goto(origin + '/#lune-pair=' + credential)
  await until(() => subscriptions.includes('A-1') && subscriptions.includes('B-1'), 'initial subscriptions')
  await composer.fill('draft A')
  await page.evaluate(() => {
    const original = FileReader.prototype.readAsDataURL
    FileReader.prototype.readAsDataURL = function (file) {
      window.finishFile = () => original.call(this, file)
      FileReader.prototype.readAsDataURL = original
    }
  })
  await page.locator('input[type=file]').first().setInputFiles({ name: 'notes.md', mimeType: 'text/markdown', buffer: Buffer.from('private fixture') })
  await page.waitForFunction(() => typeof window.finishFile === 'function')
  await choose('A-2')
  const failure = page.locator('.tool-failed-tag').filter({ hasText: '7' })
  await failure.waitFor({ state: 'attached' })
  await page.evaluate(() => window.finishFile())
  assert.equal(await composer.inputValue(), '')
  assert.equal(await files.count(), 0)
  const picker = page.locator('.composer-picker-btn:visible')
  const permission = page.locator('.composer-perm-btn:visible')
  await picker.click()
  await page.getByRole('option').filter({ hasText: 'alternate' }).click()
  await until(() => acknowledgeModel, 'model request')
  await permission.click()
  await page.getByRole('option').filter({ hasText: 'read-only' }).click()
  assert.equal(writes.length, 1)
  assert.deepEqual(writes[0].settings, { modelProfile: 'alternate' })
  acknowledgeModel()
  await until(() => writes.length === 2, 'queued permission request')
  assert.deepEqual(writes[1].settings, { permissionMode: 'read-only' })
  assert.ok(writes.every(p => p.sessionId === 'A-2'))
  await until(async () => (await permission.getAttribute('data-perm')) === 'read-only', 'committed permission')
  assert.match(await picker.innerText(), /alternate/)
  await composer.fill('message B')
  await composer.press('Enter')
  await until(() => submissions.length === 1, 'unrelated submission')
  assert.equal(submissions[0].sessionId, 'A-2')
  assert.equal(submissions[0].attachments, undefined)
  await choose('A-1')
  await files.getByText('notes.md').waitFor()
  assert.equal(await composer.inputValue(), 'draft A')
  await composer.press('Enter')
  await until(() => !!reject, 'deferred submission')
  await choose('A-2')
  await composer.fill('keep my newer draft')
  reject()
  await choose('A-1')
  await until(async () => await composer.inputValue() === 'draft A' && await files.count() === 1, 'restore failed submission')
  await choose('A-2')
  assert.equal(await composer.inputValue(), 'keep my newer draft')
  assert.equal(await files.count(), 0)
  assert.equal(await page.getByText('offline fixture', { exact: true }).filter({ visible: true }).count(), 0)
  await choose('A-1')
  await composer.press('Enter')
  await until(() => submissions.length === 3, 'retry')
  assert.deepEqual(submissions[2], submissions[1])
  const row = page.locator('.queue-item-row:visible')
  await row.waitFor()
  await reconnect('A', 'A-1')
  const editor = row.locator('textarea')
  await row.getByText('Edit', { exact: true }).click()
  assert.equal(await editor.inputValue(), draft.input)
  await row.getByText('notes.md', { exact: true }).waitFor()
  await editor.fill('updated')
  await editor.press('Enter')
  await until(() => edits.length === 1, 'queued edit')
  assert.equal(edits[0].version, 'a'.repeat(64))
  assert.equal(edits[0].attachments, undefined)
  await row.getByText('Edit', { exact: true }).click()
  await row.getByText('Remove attachments', { exact: true }).click()
  await row.getByText('Save', { exact: true }).click()
  await until(() => edits.length === 2, 'remove attachments')
  assert.deepEqual(edits[1].attachments, [])
  assert.equal(edits[1].version, 'b'.repeat(64))
  const slash = async text => {
    await until(() => composer.isEnabled(), 'composer enabled')
    await composer.fill(text)
    await composer.press('Enter')
  }
  await until(async () => (await row.count()) === 2, 'two waiting turns')
  const lastQueuedId = queued.executionId
  for (const invalid of ['/stop all', '/stop-cmd all extra', '/cancel-queue invalid']) {
    await slash(invalid)
    await page.evaluate(() => new Promise(resolve => requestAnimationFrame(resolve)))
    assert.equal(controls.length, 0)
  }
  await slash('/cancel-queue')
  await until(async () => (await row.count()) === 1, 'cancel last')
  assert.deepEqual(controls[0], { method: 'turn.cancelWaiting', sessionId: 'A-1', executionIds: [lastQueuedId] })
  await slash('/cancel-queue all')
  await until(async () => (await row.count()) === 0, 'cancel all waiting')
  assert.deepEqual(controls[1], { method: 'turn.cancelWaiting', sessionId: 'A-1', executionIds: ['earlier'] })
  await slash('/stop')
  await until(() => controls.length === 3, 'pause active')
  assert.deepEqual(controls[2], { method: 'turn.pause', sessionId: 'A-1', executionId: 'main' })
  await page.getByRole('button', { name: 'New conversation in ws B', exact: true }).click()
  await until(() => subscriptions.includes('B-3'), 'one new session')
  await reconnect('B', 'B-3')
  assert.equal(sessions.B.length, 3)
  await choose('A-2')
  await failure.waitFor({ state: 'attached' })
  assert.equal(await composer.inputValue(), 'keep my newer draft')
  await choose('A-1')
  await failure.waitFor({ state: 'detached' })
  await reconnect('A', 'A-1')
  await choose('A-2')
  await composer.fill('pending fixture body')
  await composer.press('Enter')
  await until(() => held, 'submission before lost acknowledgement')
  const pending = () => page.evaluate(() => Object.keys(localStorage).filter(k => k.startsWith('lune:pending:')).map(k => JSON.parse(localStorage.getItem(k))))
  assert.deepEqual(await pending(), [{ id: held.submissionId, source: 'A-2', action: 'turn.submit' }])
  const count = submissions.length
  await page.reload()
  await until(() => lookups.some(p => p.submissionId === held.submissionId), 'receipt lookup after reload')
  assert.ok(lookups.filter(p => p.submissionId === held.submissionId).every(p => p.w === 'A' && p.sourceSessionId === 'A-2'))
  await page.getByRole('button', { name: 'Open task' }).click()
  await until(() => composer.isEnabled(), 'restored task')
  assert.deepEqual(await pending(), [])
  assert.equal(submissions.length, count)
  await slash('/stop-cmd all')
  await until(() => controls.length === 4, 'stop commands only')
  assert.equal(controls.at(-1).method, 'command.stopMatching')
  await slash('/logs bu --cursor 0')
  await until(() => logReads.at(-1)?.cursor === 0, 'resolved log offset')
  assert.equal(logReads.at(-1).commandId, 'build')
  await slash('/logs bu')
  const log = page.locator('pre.process-log')
  const expectLog = text => until(async () => (await log.textContent()) === text, 'log ' + text)
  await expectLog('last')
  await page.getByText('Bytes no longer retained [4, 10)').waitFor()
  await page.getByRole('button', { name: 'First page' }).click()
  await expectLog('head')
  await page.getByRole('button', { name: 'Next page' }).click()
  await expectLog('middle!!')
  await page.getByRole('button', { name: 'Previous page' }).click()
  await expectLog('head')
  await page.getByRole('button', { name: 'Follow', exact: true }).click()
  await expectLog('last')
  assert.deepEqual(logReads.slice(-4).map(p => p.tail ? 'tail' : p.cursor), [0, 4, 0, 'tail'])
  await page.locator('.process-select').filter({ hasText: 'delayed' }).click()
  await until(() => delayedLog, 'pending log')
  await page.locator('.process-select').filter({ hasText: 'other' }).click()
  await expectLog('other')
  delayedLog()
  await page.evaluate(() => new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve))))
  assert.equal(await log.textContent(), 'other')
  await page.locator('.process-select').filter({ hasText: 'scroll' }).click()
  await until(() => log.evaluate(el => el.scrollTop > 100), 'follow to end')
  await log.evaluate(el => { el.scrollTop = 90 })
  const follow = page.getByRole('button', { name: 'Follow', exact: true })
  await until(async () => (await follow.getAttribute('aria-pressed')) === 'false', 'pause follow')
  await until(() => logReads.at(-1).commandId === 'scroll' && logReads.at(-1).cursor === 0, 'pinned log')
  assert.equal(await log.evaluate(el => el.scrollTop), 90)
  await follow.click()
  await until(() => log.evaluate(el => el.scrollTop > 100), 'follow again')
  // One failed list refresh and a failed initial page must recover.
  // The late list intentionally still shows running after the final page.
  const retryRow = page.locator('.process-row').filter({ hasText: 'retry' })
  await retryRow.locator('.process-select').click()
  await expectLog('retry')
  await until(() => retriedList, 'list retried')
  await until(async () => (await retryRow.locator('.process-meta').textContent()) === 'succeeded' &&
    (await page.locator('.inspector-pane .form-error').count()) === 0, 'terminal status after late list')
  assert.equal(await retryRow.getByRole('button', { name: 'Stop' }).count(), 0)
  assert.equal(await page.locator('.process-log-title').textContent(), 'retry · succeeded')
  await page.getByText('Captured output is incomplete.').waitFor()
  assert.equal(submissions.length, count)
  // xterm loads on demand and stays mounted across tab changes.
  assert.equal(terminals.length, 0)
  const terminal = page.getByRole('tab', { name: 'Terminal', exact: true })
  await terminal.click()
  await until(() => terminals.length === 1, 'terminal connected')
  const screen = page.locator('.terminal-panel:visible .xterm-screen')
  await screen.click()
  await page.keyboard.type('fixture')
  await until(() => typed.includes('fixture'), 'terminal input')
  await page.getByRole('tab', { name: 'Context', exact: true }).click()
  await screen.waitFor({ state: 'hidden' })
  await terminal.click()
  await screen.click()
  await page.keyboard.type(' second')
  await until(() => typed.includes(' second'), 'restored terminal input')
  assert.equal(terminals.length, 1)
  assert.deepEqual(errors, [])
  await page.close()
}
