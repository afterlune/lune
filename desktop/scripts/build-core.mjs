import { spawnSync } from 'node:child_process'
import { mkdirSync, readFileSync } from 'node:fs'
import { dirname, resolve } from 'node:path'
import { fileURLToPath } from 'node:url'

const scriptDirectory = dirname(fileURLToPath(import.meta.url))
const desktopDirectory = resolve(scriptDirectory, '..')
const repositoryRoot = resolve(desktopDirectory, '..')
const target = process.argv.slice(2).find(arg => arg !== '--release') || process.platform
const outputDirectory = resolve(desktopDirectory, 'resources/bin', target)
const goos = target === 'win32' ? 'windows' : target
const suffix = target === 'win32' ? '.exe' : ''
const releaseBuild = process.argv.includes('--release') || process.env.GOWORK === 'off'
let buildDirectory = resolve(repositoryRoot, 'core')
const pinnedModule = readFileSync(resolve(repositoryRoot, 'go.mod'), 'utf8').match(/github\.com\/afterlune\/lune\/core\s+(v\S+)/)?.[1]

if (!['win32', 'linux'].includes(target)) {
  throw new Error('Desktop Core builds currently support Windows x64 and Linux x64.')
}

if (!pinnedModule) throw new Error('Could not find the pinned Core version in the root go.mod.')

if (releaseBuild) {
  const result = spawnSync(process.env.GO || 'go', ['mod', 'download', '-json', `github.com/afterlune/lune/core@${pinnedModule}`], {
    cwd: repositoryRoot,
    encoding: 'utf8',
    env: { ...process.env, GOWORK: 'off' },
    stdio: ['ignore', 'pipe', 'inherit'],
  })
  if (result.error) throw result.error
  if (result.status !== 0) throw new Error('Could not download the pinned Core source.')
  try {
    buildDirectory = JSON.parse(result.stdout).Dir
  } catch {
    throw new Error('Go returned an invalid Core module download result.')
  }
}

mkdirSync(outputDirectory, { recursive: true })

for (const [cwd, packagePath, filename] of [
  [releaseBuild ? buildDirectory : resolve(repositoryRoot, 'ext/rpc'), './cmd/lune-core', `lune-core${suffix}`],
  [releaseBuild ? buildDirectory : resolve(repositoryRoot, 'ext/sandbox'), './cmd/lune-sandbox', `lune-sandbox${suffix}`],
]) {
  const outputPath = resolve(outputDirectory, filename)
  const result = spawnSync(process.env.GO || 'go', ['build', '-trimpath', '-o', outputPath, packagePath], {
    cwd,
    stdio: 'inherit',
    env: { ...process.env, GOOS: goos, GOARCH: 'amd64', CGO_ENABLED: '0', GOWORK: releaseBuild ? 'off' : resolve(repositoryRoot, 'go.work') },
  })
  if (result.error) throw result.error
  if (result.status !== 0) throw new Error(`Could not build ${packagePath}.`)
}

{
  const ptyOutputPath = resolve(outputDirectory, `lune-pty${suffix}`)
  const result = spawnSync(process.env.GO || 'go', ['build', '-trimpath', '-o', ptyOutputPath, './cmd/lune-pty'], {
    cwd: repositoryRoot,
    stdio: 'inherit',
    env: { ...process.env, GOOS: goos, GOARCH: 'amd64', CGO_ENABLED: '0', GOWORK: releaseBuild ? 'off' : resolve(repositoryRoot, 'go.work') },
  })
  if (result.error) throw result.error
  if (result.status !== 0) throw new Error('Could not build ./cmd/lune-pty.')
}

console.log(`Built lune-core, lune-sandbox, and lune-pty for ${target} x64 in ${outputDirectory} from ${releaseBuild ? 'the pinned Go module' : 'this checkout'}`)
