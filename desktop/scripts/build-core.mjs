import { spawnSync } from 'node:child_process'
import { mkdirSync } from 'node:fs'
import { dirname, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'

const scriptDirectory = dirname(fileURLToPath(import.meta.url))
const desktopDirectory = resolve(scriptDirectory, '..')
const repositoryRoot = resolve(desktopDirectory, '..')
const target = process.argv[2] || process.platform
const outputDirectory = resolve(desktopDirectory, 'resources/bin', target)
const goos = target === 'win32' ? 'windows' : target
const suffix = target === 'win32' ? '.exe' : ''
const workspaceFile = resolve(repositoryRoot, 'go.work')

if (!['win32', 'linux'].includes(target)) {
  throw new Error('Desktop Core builds currently support Windows x64 and Linux x64.')
}

mkdirSync(outputDirectory, { recursive: true })

for (const [cwd, packagePath, filename] of [
  [resolve(repositoryRoot, 'app/extensions/rpc'), './cmd/lune-core', `lune-core${suffix}`],
  [resolve(repositoryRoot, 'app/extensions/sandbox'), './cmd/lune-sandbox', `lune-sandbox${suffix}`],
]) {
  const outputPath = resolve(outputDirectory, filename)
  const result = spawnSync(process.env.GO || 'go', ['build', '-trimpath', '-o', outputPath, packagePath], {
    cwd,
    stdio: 'inherit',
    env: { ...process.env, GOOS: goos, GOARCH: 'amd64', CGO_ENABLED: '0', GOWORK: workspaceFile },
  })
  if (result.error) throw result.error
  if (result.status !== 0) throw new Error(`Could not build ${packagePath}.`)
}

{
  const ptyOutputPath = resolve(outputDirectory, `lune-pty${suffix}`)
  const result = spawnSync(process.env.GO || 'go', ['build', '-trimpath', '-o', ptyOutputPath, './app/cmd/lune-pty'], {
    cwd: repositoryRoot,
    stdio: 'inherit',
    env: { ...process.env, GOOS: goos, GOARCH: 'amd64', CGO_ENABLED: '0', GOWORK: workspaceFile },
  })
  if (result.error) throw result.error
  if (result.status !== 0) throw new Error('Could not build ./app/cmd/lune-pty.')
}

console.log(`Built lune-core, lune-sandbox, and lune-pty for ${target} x64 in ${outputDirectory} from this checkout`)
