import type { SavedConnection } from '../shared/desktop-settings.js'
import { app, safeStorage } from 'electron'
import { chmodSync, realpathSync, statSync } from 'node:fs'
import { isAbsolute, join } from 'node:path'
import { DatabaseSync } from 'node:sqlite'
import { defaultUiPreferences, normalizeUiPreferences, type UiPreferences } from '../shared/ui-preferences.js'

export const startupConfigLimit = 1024 * 1024
// A secret is either persisted as safeStorage ciphertext or kept in memory for this
// run only. Plaintext never reaches the settings database.
type Secret = { text: string; encrypted?: Buffer }
export function workspacePath(value: unknown): string {
  if (typeof value !== 'string' || !isAbsolute(value)) throw new Error('Choose an existing workspace folder.')
  try {
    const path = realpathSync.native(value)
    if (statSync(path).isDirectory()) return path
  } catch { /* report a writable, actionable path error without printing user input */ }
  throw new Error('Choose an existing workspace folder.')
}

export function remoteAddress(value: unknown): string {
  if (typeof value !== 'string') throw new Error('Enter a remote Core URL.')
  const url = new URL(value)
  if (url.protocol !== 'wss:' || url.username || url.password || url.search || url.hash) {
    throw new Error('Use a wss:// Core URL without credentials, query, or fragment.')
  }
  return url.href
}

function canEncrypt(): boolean {
  if (!safeStorage.isEncryptionAvailable()) return false
  if (process.platform !== 'linux') return true
  return ['gnome_libsecret', 'kwallet', 'kwallet5', 'kwallet6'].includes(safeStorage.getSelectedStorageBackend())
}

export class DesktopSettings {
  private readonly database: DatabaseSync
  private readonly runSecrets = new Map<string, string>()
  constructor() {
    const directory = app.getPath('userData')
    const path = join(directory, 'settings.sqlite')
    this.database = new DatabaseSync(path)
    try {
      if (process.platform !== 'win32') chmodSync(path, 0o600)
      this.database.exec('PRAGMA busy_timeout = 5000; PRAGMA foreign_keys = ON;')
      const version = this.database.prepare('PRAGMA user_version').get()?.user_version
      if (version === 0) {
        this.transaction(() => {
          this.database.exec(`
            CREATE TABLE preferences (key TEXT PRIMARY KEY, value TEXT NOT NULL);
            CREATE TABLE secrets (scope TEXT NOT NULL, name TEXT NOT NULL, encoding TEXT NOT NULL DEFAULT 'safeStorage', encrypted BLOB NOT NULL, PRIMARY KEY(scope,name));
            CREATE TABLE connections (
              mode TEXT NOT NULL, address TEXT NOT NULL, name TEXT NOT NULL,
              touched INTEGER NOT NULL, session TEXT, PRIMARY KEY(mode,address)
            );
            PRAGMA user_version = 3;
          `)
        })
      } else if (version !== 3) {
        throw new Error('Unsupported desktop settings database version.')
      }
    } catch (error) {
      this.database.close()
      throw error
    }
  }

  close() { this.database.close() }

  private transaction(work: () => void) {
    this.database.exec('BEGIN IMMEDIATE')
    try { work(); this.database.exec('COMMIT') }
    catch (error) { this.database.exec('ROLLBACK'); throw error }
  }

  preference(key: string): string | undefined {
    return this.database.prepare('SELECT value FROM preferences WHERE key = ?').get(key)?.value as string | undefined
  }

  setPreference(key: string, value: string) {
    this.database.prepare('INSERT INTO preferences VALUES(?,?) ON CONFLICT(key) DO UPDATE SET value = excluded.value').run(key, value)
  }

  uiPreferences(): UiPreferences {
    const saved = this.preference('ui.preferences')
    let parsed: unknown = {}
    try { if (saved) parsed = JSON.parse(saved) } catch { /* repair malformed preferences with defaults */ }
    const base = normalizeUiPreferences(parsed, {
      ...defaultUiPreferences,
      theme: this.preference('theme') === 'light' || this.preference('theme') === 'dark' || this.preference('theme') === 'system'
        ? this.preference('theme') as UiPreferences['theme'] : defaultUiPreferences.theme,
    })
    return base
  }

  saveUiPreferences(patch: unknown): UiPreferences {
    const next = normalizeUiPreferences(patch, this.uiPreferences())
    this.setPreference('ui.preferences', JSON.stringify(next))
    this.setPreference('theme', next.theme)
    return next
  }

  private secretKey(scope: string, name: string): string { return JSON.stringify([scope, name]) }

  private hasSecret(scope: string, name: string): boolean {
    return this.runSecrets.has(this.secretKey(scope, name)) ||
      Boolean(this.database.prepare('SELECT 1 FROM secrets WHERE scope = ? AND name = ?').get(scope, name))
  }

  private async secret(scope: string, name: string): Promise<string | undefined> {
    const transient = this.runSecrets.get(this.secretKey(scope, name))
    if (transient !== undefined) return transient
    const saved = this.database.prepare('SELECT encoding, encrypted FROM secrets WHERE scope = ? AND name = ?').get(scope, name)
    if (!saved) return undefined
    const buf = Buffer.from(saved.encrypted as Uint8Array)
    if (saved.encoding !== 'safeStorage' || !canEncrypt()) throw new Error('The system credential store is unavailable. Unlock it or enter the credential for this run.')
    try {
      const result = await safeStorage.decryptStringAsync(buf)
      return result.result
    } catch { throw new Error('A saved credential could not be unlocked. Re-enter it in settings.') }
  }

  private async protect(text: string): Promise<Secret> {
    if (!canEncrypt()) return { text }
    try {
      return { text, encrypted: await safeStorage.encryptStringAsync(text) }
    } catch {
      throw new Error('The system credential store rejected the credential. It was not saved.')
    }
  }

  private writeSecret(scope: string, name: string, value: Secret | null) {
    // Values kept for this run only have no ciphertext, so any stored copy is dropped.
    if (value?.encrypted) {
      this.database.prepare('INSERT INTO secrets(scope, name, encoding, encrypted) VALUES(?,?,?,?) ON CONFLICT(scope,name) DO UPDATE SET encoding = excluded.encoding, encrypted = excluded.encrypted')
        .run(scope, name, 'safeStorage', value.encrypted)
    } else {
      this.database.prepare('DELETE FROM secrets WHERE scope = ? AND name = ?').run(scope, name)
    }
  }

  private updateMemory(scope: string, name: string, value: Secret | null) {
    if (value) this.runSecrets.set(this.secretKey(scope, name), value.text)
    else this.runSecrets.delete(this.secretKey(scope, name))
  }

  connections(): SavedConnection[] {
    return this.database.prepare('SELECT mode,address,name FROM connections ORDER BY touched DESC').all().map((row) => ({
      mode: row.mode as SavedConnection['mode'], address: String(row.address), name: String(row.name),
      remembered: row.mode === 'remote' && this.hasSecret('remote:' + String(row.address), 'token'),
    }))
  }

  async remoteToken(url: string) {
    return this.secret('remote:' + url, 'token')
  }

  async recordConnection(mode: SavedConnection['mode'], address: string, name?: string, remember?: { token: string; save: boolean }): Promise<boolean> {
    const scope = 'remote:' + address
    const protectedToken = remember?.save ? await this.protect(remember.token) : null
    this.transaction(() => {
      this.database.prepare(`
        INSERT INTO connections(mode,address,name,touched) VALUES(?,?,coalesce(?,?),?)
        ON CONFLICT(mode,address) DO UPDATE SET name = coalesce(?,name), touched = excluded.touched
      `).run(mode, address, name ?? null, address, Date.now(), name ?? null)
      if (remember) this.writeSecret(scope, 'token', protectedToken)
    })
    if (remember) this.updateMemory(scope, 'token', protectedToken)
    return false
  }

  async saveRemoteConnection(address: string, name?: string, token?: string, rememberToken = true): Promise<void> {
    const normalized = remoteAddress(address)
    const trimmedName = typeof name === 'string' && name.trim() ? name.trim().slice(0, 120) : normalized
    const remember = typeof token === 'string' ? { token, save: rememberToken && token.length > 0 } : undefined
    await this.recordConnection('remote', normalized, trimmedName, remember)
  }

  forgetConnection(mode: SavedConnection['mode'], address: string) {
    this.transaction(() => {
      this.database.prepare('DELETE FROM connections WHERE mode = ? AND address = ?').run(mode, address)
      if (mode === 'remote') this.writeSecret('remote:' + address, 'token', null)
    })
    if (mode === 'remote') this.updateMemory('remote:' + address, 'token', null)
  }

  lastSession(mode: string, address: string): string | undefined {
    return this.database.prepare('SELECT session FROM connections WHERE mode = ? AND address = ?').get(mode, address)?.session as string | undefined
  }

  rememberSession(mode: string, address: string, session: string) {
    this.database.prepare('UPDATE connections SET session = ? WHERE mode = ? AND address = ?').run(session, mode, address)
  }
}
