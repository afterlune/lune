import fs from 'node:fs'
import path from 'node:path'
import { fileURLToPath } from 'node:url'

const scriptDir = path.dirname(fileURLToPath(import.meta.url))
const webDir = path.resolve(scriptDir, '..')
const rendererDir = path.join(webDir, 'src')
const dispatch = fs.readFileSync(path.resolve(webDir, '../app/extensions/rpc/rpcserver/methods.go'), 'utf8')
const allowed = new Set()
for (const [line] of dispatch.matchAll(/^\s*case "[^"]+\..*?":/gm)) {
  for (const [, method] of line.matchAll(/"([A-Za-z][\w.]+)"/g)) allowed.add(method)
}
if (!allowed.has('runtime.hello')) throw new Error('Runtime dispatch table not found.')

// Anchor on ".request" and read the literal that the call passes, so capability
// checks such as capabilities.includes('question.draft') never look like requests.
const ANCHOR_RE = /\.request\b/g
const CALL_RE = /^\s*(['"`])([A-Za-z][\w.]*)\1/
const WINDOW = 300

function requestedMethods(source) {
  const methods = new Set()
  for (const match of source.matchAll(ANCHOR_RE)) {
    const afterAnchor = source.slice(match.index + match[0].length, match.index + match[0].length + WINDOW)
    const paren = afterAnchor.indexOf('(')
    if (paren < 0) continue
    const gap = afterAnchor.slice(0, paren)
    if (/[()'"`]/.test(gap)) continue
    const call = CALL_RE.exec(afterAnchor.slice(paren + 1))
    if (call && call[2].includes('.')) methods.add(call[2])
  }
  return methods
}

function walk(dir) {
  const out = []
  for (const entry of fs.readdirSync(dir, { withFileTypes: true })) {
    const full = path.join(dir, entry.name)
    if (entry.isDirectory()) out.push(...walk(full))
    else if (/\.(ts|tsx)$/.test(entry.name)) out.push(full)
  }
  return out
}

const missing = new Map()
for (const file of walk(rendererDir)) {
  for (const method of requestedMethods(fs.readFileSync(file, 'utf8'))) {
    if (allowed.has(method)) continue
    if (!missing.has(method)) missing.set(method, new Set())
    missing.get(method).add(path.relative(webDir, file))
  }
}

if (missing.size > 0) {
  const lines = [...missing].map(([method, files]) => `  - ${method} (${[...files].join(', ')})`)
  console.error(`runtime method check failed: ${missing.size} requested method(s) absent from runtime dispatch:\n${lines.join('\n')}`)
  process.exit(1)
}

console.log(`runtime method check passed (${allowed.size} runtime methods checked against literal Web requests).`)
