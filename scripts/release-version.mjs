import { readFileSync } from 'node:fs'

const read = path => readFileSync(new URL('../' + path, import.meta.url), 'utf8')
const version = read('app/internal/release/VERSION').trim()
const tag = 'v' + version
if (!/^(0|[1-9]\d*)\.(0|[1-9]\d*)\.(0|[1-9]\d*)$/.test(version) || process.argv[2] !== tag ||
    (process.env.GITHUB_REF_TYPE === 'tag' && process.env.GITHUB_REF_NAME !== tag)) {
  throw new Error(`Expected release argument and any GitHub tag to match ${tag}`)
}
const pkg = JSON.parse(read('desktop/package.json'))
const lock = JSON.parse(read('desktop/package-lock.json'))
if ([pkg.version, lock.version, lock.packages[''].version].some(v => v !== version)) {
  throw new Error(`Sync desktop metadata with: cd desktop && npm version ${version} --no-git-tag-version --allow-same-version`)
}
