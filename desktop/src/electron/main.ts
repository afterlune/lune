import { app, BrowserWindow, desktopCapturer, dialog, globalShortcut, ipcMain, nativeTheme } from 'electron'
import { randomUUID } from 'node:crypto'
import { spawn, type ChildProcessWithoutNullStreams } from 'node:child_process'
import { constants, existsSync, statSync } from 'node:fs'
import { open, writeFile } from 'node:fs/promises'
import { StringDecoder } from 'node:string_decoder'
import { dirname, join, resolve } from 'node:path'
import { fileURLToPath, pathToFileURL } from 'node:url'
import WebSocket from 'ws'
import { JsonRpcPeer, type JsonRpcNotification } from '../shared/jsonrpc.js'
import { isThemePreference, windowColors } from '../shared/theme.js'
import type { DesktopConnectionOptions, WorkspaceRecord, ProviderModelInfo, ProviderTestInput, ProviderTestResult } from '../shared/desktop-settings.js'
import { DesktopSettings, remoteAddress, startupConfigLimit, workspacePath } from './settings.js'

const currentDirectory = dirname(fileURLToPath(import.meta.url))
const developmentServer = process.env.ELECTRON_RENDERER_URL
const rendererFileURL = pathToFileURL(resolve(currentDirectory, '../renderer/index.html')).toString()
const allowedRuntimeMethods = new Set([
  'runtime.hello', 'runtime.subscribe', 'runtime.unsubscribe', 'runtime.state', 'runtime.pending',
  'workspace.info', 'workspace.listDirectory', 'workspace.readFile',
  'review.start', 'review.get', 'analysis.apply',
  'diagnosis.start', 'diagnosis.get',
  'session.create', 'session.get', 'session.view', 'session.history', 'session.historyPage', 'session.list', 'session.search',
  'session.setSettings', 'session.setTitle', 'session.setArchived', 'session.delete', 'session.fork', 'session.rebind',
  'session.rewindPreview', 'session.rewind', 'session.compact',
  'turn.replaceHistory', 'turn.changes',
  'goal.get', 'goal.create', 'goal.pause', 'goal.resume', 'goal.edit', 'goal.setBudget', 'goal.clear',
  'command.list', 'command.read', 'command.stop', 'command.resolve', 'command.stopMatching',
  'mcp.servers', 'mcp.enable', 'mcp.disable', 'mcp.listPrompts', 'mcp.getPrompt',
  'mcp.listResources', 'mcp.listResourceTemplates', 'mcp.readResource',
  'model.list', 'turn.lookupSubmission', 'turn.submit', 'turn.interrupt', 'turn.recover', 'turn.pauseRecovery', 'turn.discardPaused',
  'permission.get',
  'turn.cancelQueued', 'turn.cancelWaiting', 'turn.pause', 'turn.cancelPending', 'turn.queuedInput', 'turn.replaceQueued', 'turn.implementPlan',
  'approval.resolve', 'question.resolve', 'question.saveDraft', 'interaction.resolve', 'toolRecovery.resolve',
])
let mainWindow: BrowserWindow | null = null
let peer: JsonRpcPeer | null = null
let socket: WebSocket | null = null
let coreProcess: ChildProcessWithoutNullStreams | null = null
let coreExit: Promise<void> | null = null
let lastConnection: DesktopConnectionOptions | null = null
const terminals = new Map<string, ChildProcessWithoutNullStreams>()
let quitting = false
let settings: DesktopSettings
let connectionNotice = ''
let settingsWrite = Promise.resolve()
let runtimeChange = Promise.resolve()

function serial<T>(task: Promise<unknown>, work: () => Promise<T>, setPending: (pending: Promise<void>) => void): Promise<T> {
  const result = task.then(work)
  setPending(result.then(() => undefined, () => undefined))
  return result
}
const defaultShortcut = 'CommandOrControl+Shift+Space'
let quickShortcut = defaultShortcut
let expandedWindow: { bounds: Electron.Rectangle; maximized: boolean } | null = null

function toggleQuickWindow(): void {
  if (!mainWindow || mainWindow.isDestroyed()) createMainWindow()
  const window = mainWindow!
  if (window.isMinimized()) window.restore()
  if (expandedWindow) {
    const { bounds, maximized } = expandedWindow
    expandedWindow = null
    window.setAlwaysOnTop(false)
    window.setMinimumSize(980, 680)
    window.setBounds(bounds)
    if (maximized) window.maximize()
  } else {
    expandedWindow = { bounds: window.getNormalBounds(), maximized: window.isMaximized() }
    if (window.isMaximized()) window.unmaximize()
    window.setMinimumSize(440, 440)
    window.setSize(680, 600)
    window.center()
    window.setAlwaysOnTop(true)
  }
  window.show()
  window.focus()
  window.webContents.send('desktop:quick-mode', Boolean(expandedWindow))
}

function registerQuickShortcut(accelerator: string): boolean {
  try { return globalShortcut.register(accelerator, toggleQuickWindow) } catch { return false }
}

function sendNotification(notification: JsonRpcNotification): void {
  if (mainWindow && !mainWindow.isDestroyed()) mainWindow.webContents.send('runtime:notification', notification)
}

function assertMainWindow(event: Electron.IpcMainInvokeEvent): void {
  if (!mainWindow || event.sender !== mainWindow.webContents || event.senderFrame !== mainWindow.webContents.mainFrame) throw new Error('Untrusted IPC sender')
}

function coreExecutable(): string {
  const suffix = process.platform === 'win32' ? '.exe' : ''
  const candidates = [
    process.env.LUNE_CORE_BIN,
    join(process.resourcesPath, 'bin', `lune-core${suffix}`),
    resolve(currentDirectory, '../../resources/bin', process.platform === 'win32' ? 'win32' : 'linux', `lune-core${suffix}`),
  ].filter((value): value is string => Boolean(value))
  const binary = candidates.find(existsSync)
  if (!binary) throw new Error('lune-core was not found. Build the desktop app with `npm run build:core`.')
  return binary
}

function ptyExecutable(): string {
  const suffix = process.platform === 'win32' ? '.exe' : ''
  const platformDir = process.platform === 'win32' ? 'win32' : 'linux'
  const candidates = [
    process.env.LUNE_PTY_BIN,
    join(process.resourcesPath, 'bin', `lune-pty${suffix}`),
    resolve(currentDirectory, '../../resources/bin', platformDir, `lune-pty${suffix}`),
    resolve(currentDirectory, '../../../bin', `lune-pty${suffix}`),
  ].filter((value): value is string => Boolean(value))
  const binary = candidates.find(existsSync)
  if (!binary) throw new Error('lune-pty was not found. Build it with `npm run build:core` or `go build -o bin/lune-pty ./app/cmd/lune-pty`.')
  return binary
}

function closeAllTerminals(): void {
  for (const [id, child] of terminals) {
    terminals.delete(id)
    try { child.stdin.write(JSON.stringify({ type: 'close' }) + '\n') } catch { /* ignore */ }
    try { child.stdin.end() } catch { /* ignore */ }
    if (child.exitCode === null) {
      setTimeout(() => {
        if (child.exitCode === null) {
          try { child.kill() } catch { /* ignore */ }
        }
      }, 250)
    }
  }
}

function attachPeer(nextPeer: JsonRpcPeer): void {
  peer = nextPeer
  nextPeer.onNotification((notification) => {
    if (peer === nextPeer) sendNotification(notification)
  })
}

async function disconnectRuntime(): Promise<void> {
  closeAllTerminals()
  const activePeer = peer
  peer = null
  activePeer?.fail(new Error('Connection closed'))

  const activeSocket = socket
  socket = null
  if (activeSocket && activeSocket.readyState < WebSocket.CLOSING) activeSocket.close(1000, 'Application disconnected')

  const activeProcess = coreProcess
  const activeExit = coreExit
  coreProcess = null
  coreExit = null
  if (activeProcess && activeExit) {
    activeProcess.stdin.end()
    const exited = await Promise.race([
      activeExit.then(() => true),
      new Promise<boolean>((resolveTimeout) => setTimeout(() => resolveTimeout(false), 12_000)),
    ])
    if (!exited && activeProcess.exitCode === null) activeProcess.kill()
  }
}

function nativeBackground(): string {
  return nativeTheme.shouldUseDarkColors ? windowColors.dark : windowColors.light
}

nativeTheme.on('updated', () => mainWindow?.setBackgroundColor(nativeBackground()))

ipcMain.handle('desktop:get-theme', (event) => {
  assertMainWindow(event)
  return nativeTheme.themeSource
})

ipcMain.handle('desktop:set-theme', (event, preference: unknown) => {
  assertMainWindow(event)
  if (!isThemePreference(preference)) throw new Error('Invalid appearance preference.')
  if (preference === nativeTheme.themeSource) return
  settings.setPreference('theme', preference)
  nativeTheme.themeSource = preference
  mainWindow?.setBackgroundColor(nativeBackground())
})

function createMainWindow(): void {
  mainWindow = new BrowserWindow({
    width: 1440,
    height: 960,
    minWidth: 980,
    minHeight: 680,
    title: 'Lune',
    backgroundColor: nativeBackground(),
    webPreferences: {
      preload: join(currentDirectory, '../preload/preload.js'),
      contextIsolation: true,
      nodeIntegration: false,
      sandbox: true,
    },
  })

  mainWindow.webContents.setWindowOpenHandler(() => ({ action: 'deny' }))
  mainWindow.webContents.on('will-navigate', (event, targetURL) => {
    if (developmentServer) {
      try {
        if (new URL(targetURL).origin === new URL(developmentServer).origin) return
      } catch { /* block malformed navigation URLs */ }
    }
    if (targetURL === rendererFileURL || targetURL.startsWith(`${rendererFileURL}#`)) return
    event.preventDefault()
  })

  if (developmentServer) void mainWindow.loadURL(developmentServer)
  else void mainWindow.loadFile(join(currentDirectory, '../renderer/index.html'))
  mainWindow.on('closed', () => { mainWindow = null; expandedWindow = null })
}

ipcMain.handle('desktop:select-workspace', async (event) => {
  assertMainWindow(event)
  const selection = await dialog.showOpenDialog(mainWindow!, { properties: ['openDirectory', 'createDirectory'] })
  return selection.canceled ? null : selection.filePaths[0] ?? null
})

ipcMain.handle('desktop:quick-mode', (event) => {
  assertMainWindow(event)
  return Boolean(expandedWindow)
})

ipcMain.handle('desktop:quick-toggle', (event) => {
  assertMainWindow(event)
  toggleQuickWindow()
})

ipcMain.handle('desktop:shortcut', (event) => {
  assertMainWindow(event)
  if (!globalShortcut.isRegistered(quickShortcut)) throw new Error('The quick window shortcut is unavailable. Choose another in Connection settings.')
  return quickShortcut
})

ipcMain.handle('desktop:set-shortcut', (event, value: unknown) => {
  assertMainWindow(event)
  const accelerator = typeof value === 'string' ? value.trim() : ''
  if (!accelerator || accelerator.length > 100) throw new Error('Enter an Electron shortcut such as Control+Alt+Space.')
  if (accelerator === quickShortcut && globalShortcut.isRegistered(quickShortcut)) return quickShortcut
  if (!registerQuickShortcut(accelerator)) throw new Error('This shortcut is invalid or already in use.')
  try { settings.setPreference('shortcut', accelerator) }
  catch (error) { globalShortcut.unregister(accelerator); throw error }
  globalShortcut.unregister(quickShortcut)
  quickShortcut = accelerator
  return quickShortcut
})

ipcMain.handle('desktop:save-markdown', async (event, markdown: unknown) => {
  assertMainWindow(event)
  if (typeof markdown !== 'string') throw new Error('Conversation export must be Markdown text.')
  const result = await dialog.showSaveDialog(mainWindow!, {
    defaultPath: 'lune-conversation.md', filters: [{ name: 'Markdown', extensions: ['md'] }],
  })
  if (result.filePath && !result.canceled) await writeFile(result.filePath, markdown, 'utf8')
})

ipcMain.handle('desktop:screenshot', async (event) => {
  assertMainWindow(event)
  const sources = (await desktopCapturer.getSources({ types: ['screen'], thumbnailSize: { width: 1600, height: 1200 } }))
    .filter((source) => !source.thumbnail.isEmpty())
  if (!sources.length) throw new Error('No display is available for capture. Check your system screen capture permissions.')
  const result = await dialog.showMessageBox(mainWindow!, {
    title: 'Attach a screenshot', message: 'Choose a display to attach to the draft',
    buttons: ['Cancel', ...sources.map((source) => source.name)], cancelId: 0, defaultId: 0, noLink: true,
  })
  const selected = sources[result.response - 1]
  if (!selected) return null
  const data = selected.thumbnail.toJPEG(82)
  return { name: 'screenshot.jpg', mediaType: 'image/jpeg', data: data.toString('base64'), size: data.length }
})

function localRequest<T>(method: string, data: unknown): Promise<T> {
  const body = JSON.stringify(data)
  if (Buffer.byteLength(body) > 2 * 1024 * 1024) throw new Error('Local settings request is too large.')
  return new Promise((resolveRequest, reject) => {
    const child = spawn(coreExecutable(), ['local-request', method], { stdio: ['pipe', 'pipe', 'ignore'], windowsHide: true })
    const deadline = setTimeout(() => child.kill(), 45_000)
    let reply = ''
    child.stdout.setEncoding('utf8').on('data', (part: string) => {
      reply += part
      if (reply.length > 8 * 1024 * 1024) child.kill()
    })
    child.once('error', () => reject(new Error('Cannot start the local service.')))
    child.once('close', (code) => {
      clearTimeout(deadline)
      if (code !== 0) return reject(new Error('Local request failed. Check your configuration and workspace.'))
      try { resolveRequest(JSON.parse(reply) as T) }
      catch { reject(new Error('Invalid local service response.')) }
    })
    child.stdin.on('error', () => { /* the exit status reports transport failures */ })
    child.stdin.end(body)
  })
}

function configScope(workspace: unknown) { return workspace === '' ? '' : workspacePath(workspace) }

ipcMain.handle('settings:config', (event, scope: unknown) => {
  assertMainWindow(event)
  return localRequest('config/get', { scope: configScope(scope) })
})

ipcMain.handle('settings:ui-preferences', (event) => {
  assertMainWindow(event)
  return settings.uiPreferences()
})

ipcMain.handle('settings:save-ui-preferences', (event, patch: unknown) => {
  assertMainWindow(event)
  return settings.saveUiPreferences(patch)
})

ipcMain.handle('settings:import', async (event) => {
  assertMainWindow(event)
  const result = await dialog.showOpenDialog(mainWindow!, { properties: ['openFile'], filters: [{ name: 'Core configuration', extensions: ['json'] }] })
  if (result.canceled || !result.filePaths[0]) return null
  const flags = process.platform === 'linux' ? constants.O_RDONLY | constants.O_NONBLOCK : constants.O_RDONLY
  const file = await open(result.filePaths[0], flags)
  try {
    const info = await file.stat()
    if (!info.isFile() || info.size > startupConfigLimit) throw new Error('Select a JSON file of at most 1 MiB.')
    const buffer = Buffer.alloc(startupConfigLimit + 1)
    let size = 0
    while (size < buffer.length) {
      const { bytesRead } = await file.read(buffer, size, buffer.length - size, null)
      if (!bytesRead) break
      size += bytesRead
    }
    if (size > startupConfigLimit) throw new Error('The configuration file exceeds 1 MiB.')
    return localRequest('config/import', { text: buffer.toString('utf8', 0, size) })
  } finally { await file.close() }
})

ipcMain.handle('settings:save-config', (event, scope: unknown, document: unknown, importId?: string) => {
  assertMainWindow(event)
  return serial(settingsWrite, () => localRequest('config/save', { scope: configScope(scope), document, importId }), (pending) => { settingsWrite = pending })
})

ipcMain.handle('settings:reset-workspace', (event, workspace: unknown) => {
  assertMainWindow(event)
  return serial(settingsWrite, () => localRequest('config/reset', { scope: workspacePath(workspace) }), (pending) => { settingsWrite = pending })
})

ipcMain.handle('settings:fetch-provider-models', async (event, scope: unknown, provider: unknown) => {
  assertMainWindow(event)
  if (typeof provider !== 'string' || !provider.trim()) throw new Error('Provider name is required.')
  const normalizedScope = typeof scope === 'string' && scope ? configScope(scope) : ''
  const result = await localRequest<{ models: ProviderModelInfo[] }>('providers/models', { scope: normalizedScope, provider: provider.trim() })
  return result.models
})

ipcMain.handle('settings:test-provider', async (event, scope: unknown, rawInput: unknown): Promise<ProviderTestResult> => {
  assertMainWindow(event)
  if (!rawInput || typeof rawInput !== 'object' || Array.isArray(rawInput)) throw new Error('Provider details are required.')
  const input = rawInput as Partial<ProviderTestInput>
  if (typeof input.provider !== 'string' || input.provider.length > 120 || typeof input.baseURL !== 'string' || input.baseURL.length > 2048) throw new Error('Enter a provider name and URL.')
  const normalizedScope = typeof scope === 'string' && scope ? configScope(scope) : ''
  return localRequest<ProviderTestResult>('providers/test', { ...input, scope: normalizedScope })
})

function connectionAddress(connection: DesktopConnectionOptions) {
  return connection.mode === 'local' ? connection.workspace : connection.url
}

ipcMain.handle('settings:connections', (event) => {
  assertMainWindow(event)
  return { items: settings.connections(), notice: connectionNotice }
})

ipcMain.handle('settings:save-remote', (event, input: { url?: unknown; name?: unknown; token?: unknown; rememberToken?: unknown }) => {
  assertMainWindow(event)
  if (typeof input?.url !== 'string') throw new Error('Enter a remote Core URL.')
  if (input.token !== undefined && typeof input.token !== 'string') throw new Error('Invalid token.')
  const name = typeof input.name === 'string' ? input.name : undefined
  const remember = typeof input.rememberToken === 'boolean' ? input.rememberToken : true
  return serial(settingsWrite, () => settings.saveRemoteConnection(input.url as string, name, input.token as string | undefined, remember), (pending) => { settingsWrite = pending })
})

ipcMain.handle('settings:forget-connection', async (event, mode: unknown, address: unknown) => {
  assertMainWindow(event)
  if (mode !== 'local' && mode !== 'remote') throw new Error('Invalid connection type.')
  if (typeof address !== 'string' || address.length > 4096) throw new Error('Invalid connection address.')
  const answer = await dialog.showMessageBox(mainWindow!, {
    type: 'question', message: 'Remove this saved connection?',
    detail: 'Workspace configuration and conversations will remain available.',
    buttons: ['Cancel', 'Remove'], cancelId: 0, defaultId: 0,
  })
  if (answer.response !== 1) return
  settings.forgetConnection(mode, address)
  if (lastConnection?.mode === mode && connectionAddress(lastConnection) === address) lastConnection = null
})

ipcMain.handle('settings:last-session', (event) => {
  assertMainWindow(event)
  if (lastConnection?.mode === 'local') {
    const path = lastConnection.workspace
    return localRequest<WorkspaceRecord[]>('index', {}).then(records => records.find(item => item.path === path)?.lastSessionId || null)
  }
  return lastConnection ? settings.lastSession(lastConnection.mode, connectionAddress(lastConnection)) ?? null : null
})

ipcMain.handle('settings:remember-session', (event, mode: unknown, address: unknown, session: unknown) => {
  assertMainWindow(event)
  if (!peer || !lastConnection || mode !== lastConnection.mode || typeof session !== 'string' || !session || session.length > 160) return
  const normalized = mode === 'local' ? workspacePath(address) : remoteAddress(address)
  if (normalized !== connectionAddress(lastConnection)) return
  if (mode === 'local') return localRequest('workspaces/active-session', { path: normalized, sessionId: session })
  settings.rememberSession(lastConnection.mode, normalized, session)
})

ipcMain.handle('settings:workspaces', (event) => {
  assertMainWindow(event)
  return localRequest('index', {})
})

ipcMain.handle('settings:close-workspace', (event, id: unknown) => {
  assertMainWindow(event)
  if (typeof id !== 'string' || !id.trim()) throw new Error('Workspace id is required.')
  return localRequest('close-workspace', { id: id.trim() })
})

ipcMain.handle('settings:save-workspace-permission', (event, workspace: unknown, mode: unknown) => {
  assertMainWindow(event)
  if (typeof workspace !== 'string' || !workspace.trim()) throw new Error('Workspace path is required.')
  if (mode !== 'read-only' && mode !== 'workspace' && mode !== 'full-access') throw new Error('Invalid permission mode.')
  return localRequest('workspaces/permission', { path: workspacePath(workspace), permissionMode: mode })
})

async function openRuntime(options: DesktopConnectionOptions): Promise<unknown> {
  if (!options || (options.mode !== 'local' && options.mode !== 'remote')) throw new Error('Choose a valid connection type.')
  let suppliedToken = ''
  if (options.mode === 'local') {
    options = { mode: 'local', workspace: workspacePath(options.workspace) }
  } else {
    const url = remoteAddress(options.url)
    if (typeof options.token !== 'string' || options.token.trim() !== options.token) throw new Error('Enter a token without surrounding whitespace.')
    suppliedToken = options.token
    const token = suppliedToken || (lastConnection?.mode === 'remote' && lastConnection.url === url ? lastConnection.token : '') || await settings.remoteToken(url)
    if (!token) throw new Error('Enter the Core access token.')
    const name = typeof options.name === 'string' ? options.name.trim().slice(0, 120) || undefined : undefined
    options = { ...options, url, token, name }
  }
  await disconnectRuntime()

  let nextPeer: JsonRpcPeer
  let finishLocalStartup: (() => void) | undefined
  if (options.mode === 'local') {
    const binary = coreExecutable()
    const child = spawn(binary, ['local', options.workspace], { stdio: ['pipe', 'pipe', 'pipe'], windowsHide: true, env: { ...process.env } })
    coreProcess = child
    coreExit = new Promise((resolveExit) => child.once('close', () => resolveExit()))
    // Keep provider diagnostics off Electron's console. Core startup errors
    // are reported through the connection result with credentials redacted.
    let diagnostics = ''
    let connecting = true
    child.stderr.setEncoding('utf8').on('data', (part: string) => {
      if (connecting && diagnostics.length < 8192) diagnostics += part
    })
    nextPeer = new JsonRpcPeer((message) => {
      if (!child.stdin.writable) throw new Error('lune-core input is closed')
      child.stdin.write(`${message}\n`)
    })
    let pending = ''
    const decoder = new StringDecoder('utf8')
    child.stdout.on('data', (chunk: Buffer) => {
      pending += decoder.write(chunk)
      for (;;) {
        const lineEnd = pending.indexOf('\n')
        if (lineEnd < 0) break
        const line = pending.slice(0, lineEnd).trim()
        pending = pending.slice(lineEnd + 1)
        if (line) nextPeer.receive(line)
      }
    })
    child.once('error', (error) => nextPeer.fail(error))
    child.once('close', (code, signal) => {
      const detail = connecting && diagnostics ? diagnostics.trim() : ''
      nextPeer.fail(new Error(detail || `lune-core exited (${code ?? signal ?? 'unknown'})`))
    })
    child.stdin.on('error', () => { /* let close report the startup error */ })
    finishLocalStartup = () => {
      connecting = false
      diagnostics = ''
    }
  } else {
    const nextSocket = new WebSocket(options.url, { headers: { Authorization: `Bearer ${options.token}` } })
    socket = nextSocket
    nextPeer = new JsonRpcPeer((message) => {
      if (nextSocket.readyState !== WebSocket.OPEN) throw new Error('Remote Core is disconnected')
      nextSocket.send(message)
    })
    nextSocket.on('message', (data) => nextPeer.receive(data.toString()))
    nextSocket.on('error', (error) => nextPeer.fail(new Error(`Remote Core connection failed: ${error.message}`)))
    nextSocket.on('close', (code) => nextPeer.fail(new Error(`Remote Core disconnected (${code})`)))
    await new Promise<void>((resolveOpen, rejectOpen) => {
      const timer = setTimeout(() => rejectOpen(new Error('Remote Core connection timed out')), 15_000)
      nextSocket.once('open', () => { clearTimeout(timer); resolveOpen() })
      nextSocket.once('error', (error) => { clearTimeout(timer); rejectOpen(error) })
    })
  }

  attachPeer(nextPeer)
  try {
    const hello = await nextPeer.request('runtime.hello', { clientName: 'Lune Desktop', clientVersion: app.getVersion() })
    finishLocalStartup?.()
    connectionNotice = ''
    const remember = options.mode === 'remote' && suppliedToken && typeof options.rememberToken === 'boolean'
      ? { token: options.token, save: options.rememberToken } : undefined
    try {
      const transient = await settings.recordConnection(options.mode, connectionAddress(options), options.mode === 'remote' ? options.name : undefined, remember)
      if (transient) connectionNotice = 'The system credential store is unavailable. This token is remembered only until the app closes.'
    } catch {
      connectionNotice = 'The connection is active, but its settings could not be saved.'
    }
    lastConnection = options
    return hello
  } catch (error) {
    await disconnectRuntime()
    throw error
  }
}

ipcMain.handle('runtime:connect', async (event, options: DesktopConnectionOptions) => {
  assertMainWindow(event)
  return serial(runtimeChange, () => openRuntime(options), (pending) => { runtimeChange = pending })
})

ipcMain.handle('runtime:reconnect', async (event) => {
  assertMainWindow(event)
  return serial(runtimeChange, async () => {
    if (!lastConnection) throw new Error('Connect to a Core before reconnecting.')
    const options = lastConnection.mode === 'remote' ? { ...lastConnection, rememberToken: undefined } : lastConnection
    return openRuntime(options)
  }, (pending) => { runtimeChange = pending })
})

ipcMain.handle('runtime:request', async (event, message: { method?: unknown; params?: unknown }) => {
  assertMainWindow(event)
  if (typeof message?.method !== 'string' || !allowedRuntimeMethods.has(message.method)) throw new Error('This Runtime Protocol method is not available to the frontend.')
  const requestPeer = peer
  if (!requestPeer) throw new Error('Connect to Core first.')
  const result = await requestPeer.request(message.method, message.params ?? {}, message.method === 'session.compact' ? 600_000 : undefined)
  return result
})

ipcMain.handle('runtime:close', async (event, forget = false) => {
  assertMainWindow(event)
  return serial(runtimeChange, async () => {
    await disconnectRuntime()
    if (forget) lastConnection = null
  }, (pending) => { runtimeChange = pending })
})

ipcMain.handle('terminal:open', (event, rawInput?: { cwd?: unknown; cols?: unknown; rows?: unknown }) => {
  assertMainWindow(event)
  const fallbackCwd = lastConnection?.mode === 'local' ? lastConnection.workspace : ''
  const cwd = typeof rawInput?.cwd === 'string' && rawInput.cwd.trim() ? rawInput.cwd.trim() : fallbackCwd
  if (!cwd) throw new Error('Select a local workspace before opening a terminal.')
  const resolvedCwd = resolve(cwd)
  if (!existsSync(resolvedCwd) || !statSync(resolvedCwd).isDirectory()) {
    throw new Error('Terminal working directory does not exist.')
  }
  const cols = typeof rawInput?.cols === 'number' && Number.isFinite(rawInput.cols) ? Math.max(20, Math.min(500, Math.round(rawInput.cols))) : 80
  const rows = typeof rawInput?.rows === 'number' && Number.isFinite(rawInput.rows) ? Math.max(5, Math.min(200, Math.round(rawInput.rows))) : 24

  const id = randomUUID()
  const child = spawn(ptyExecutable(), ['--cwd', resolvedCwd, '--cols', String(cols), '--rows', String(rows)], {
    cwd: resolvedCwd,
    stdio: ['pipe', 'pipe', 'pipe'],
    windowsHide: true,
  })
  terminals.set(id, child)

  const decoder = new StringDecoder('utf8')
  let buffer = ''
  const sendTerminalEvent = (payload: Record<string, unknown>) => {
    if (mainWindow && !mainWindow.isDestroyed()) {
      mainWindow.webContents.send('terminal:event', { id, ...payload })
    }
  }
  child.stdout.on('data', (chunk: Buffer) => {
    buffer += decoder.write(chunk)
    for (;;) {
      const nl = buffer.indexOf('\n')
      if (nl < 0) break
      const line = buffer.slice(0, nl).trim()
      buffer = buffer.slice(nl + 1)
      if (!line) continue
      try {
        const parsed = JSON.parse(line) as Record<string, unknown>
        sendTerminalEvent(parsed)
      } catch { /* ignore malformed helper output */ }
    }
  })
  child.on('error', (error) => {
    terminals.delete(id)
    sendTerminalEvent({ type: 'error', message: error.message })
    sendTerminalEvent({ type: 'exit', code: -1 })
  })
  child.on('exit', (code) => {
    const rest = (buffer + decoder.end()).trim()
    if (rest) {
      try { sendTerminalEvent(JSON.parse(rest) as Record<string, unknown>) } catch { /* ignore */ }
    }
    if (terminals.delete(id)) {
      sendTerminalEvent({ type: 'exit', code: code ?? 0 })
    }
  })
  child.stdin.on('error', () => { /* handled on exit */ })
  return { id }
})

ipcMain.handle('terminal:write', (event, rawInput?: { id?: unknown; data?: unknown }) => {
  assertMainWindow(event)
  if (typeof rawInput?.id !== 'string' || typeof rawInput?.data !== 'string') return
  const child = terminals.get(rawInput.id)
  if (!child || child.exitCode !== null) return
  try {
    child.stdin.write(JSON.stringify({ type: 'data', data: rawInput.data }) + '\n')
  } catch { /* ignore */ }
})

ipcMain.handle('terminal:resize', (event, rawInput?: { id?: unknown; cols?: unknown; rows?: unknown }) => {
  assertMainWindow(event)
  if (typeof rawInput?.id !== 'string') return
  const child = terminals.get(rawInput.id)
  if (!child || child.exitCode !== null) return
  const cols = typeof rawInput?.cols === 'number' && Number.isFinite(rawInput.cols) ? Math.max(20, Math.min(500, Math.round(rawInput.cols))) : 80
  const rows = typeof rawInput?.rows === 'number' && Number.isFinite(rawInput.rows) ? Math.max(5, Math.min(200, Math.round(rawInput.rows))) : 24
  try {
    child.stdin.write(JSON.stringify({ type: 'resize', cols, rows }) + '\n')
  } catch { /* ignore */ }
})

ipcMain.handle('terminal:close', (event, rawInput?: { id?: unknown }) => {
  assertMainWindow(event)
  if (typeof rawInput?.id !== 'string') return
  const child = terminals.get(rawInput.id)
  if (!child) return
  terminals.delete(rawInput.id)
  try { child.stdin.write(JSON.stringify({ type: 'close' }) + '\n') } catch { /* ignore */ }
  try { child.stdin.end() } catch { /* ignore */ }
  setTimeout(() => {
    if (child.exitCode === null) {
      try { child.kill() } catch { /* ignore */ }
    }
  }, 250)
})

app.whenReady().then(() => {
  settings = new DesktopSettings()
  const theme = settings.preference('theme')
  nativeTheme.themeSource = isThemePreference(theme) ? theme : 'light'
  quickShortcut = settings.preference('shortcut') || defaultShortcut
  registerQuickShortcut(quickShortcut)
  createMainWindow()
}).catch(() => {
  dialog.showErrorBox('Lune settings are unavailable', 'The settings database could not be opened or upgraded. The original settings have been left in place.')
  app.quit()
})
app.on('will-quit', () => {
  globalShortcut.unregisterAll()
  settings?.close()
})
app.on('activate', () => { if (BrowserWindow.getAllWindows().length === 0) createMainWindow() })
app.on('before-quit', (event) => {
  if (quitting) return
  event.preventDefault()
  quitting = true
  void Promise.all([settingsWrite, runtimeChange]).then(disconnectRuntime).finally(() => app.quit())
})
app.on('window-all-closed', () => { if (process.platform !== 'darwin') app.quit() })
