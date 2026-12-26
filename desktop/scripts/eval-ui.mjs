// Exercise the built application with an empty profile. Do not inherit any
// live Core connection, desktop configuration, or browser session.
import { strict as assert } from 'node:assert'
import { mkdtemp, rm } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join, resolve } from 'node:path'
import { _electron, firefox } from 'playwright'
import { exerciseWorkbench } from './eval-workbench.mjs'

const home = await mkdtemp(join(tmpdir(), 'lune-ui-'))
const env = { HOME: home, PATH: '/usr/bin:/bin', LANG: 'C.UTF-8', XDG_CONFIG_HOME: home, XDG_CACHE_HOME: home }
async function appearance(page, change) {
  page.setDefaultTimeout(10000)
  const picker = page.locator('.appearance select')
  await picker.waitFor()
  if (change) await picker.selectOption('dark')
  await page.waitForFunction(() => document.documentElement.dataset.theme === 'dark')
  assert.equal(await picker.inputValue(), 'dark')
  assert.equal(await page.locator('input[type=password]').count(), 1)
}
async function web() {
  const browser = await firefox.launch({ env })
  try {
    const serveAssets = (page, origin) => page.route('**/*', async route => {
      const url = new URL(route.request().url())
      if (url.origin !== origin) return route.abort()
      const path = resolve('dist', '.' + (url.pathname === '/' ? '/index.html' : url.pathname))
      if (!path.startsWith(resolve('dist') + '/')) return route.abort()
      try { await route.fulfill({ path }) }
      catch { await route.fulfill({ status: 404 }) }
    })
    const page = await browser.newPage()
    await serveAssets(page, 'http://localhost')
    await page.goto('http://localhost/')
    await appearance(page, true)
    await page.reload()
    await appearance(page, false)
    assert.equal(await page.evaluate(() => JSON.parse(localStorage.getItem('lune:ui-preferences')).theme), 'dark')
    await exerciseWorkbench(browser, serveAssets)
  } finally { await browser.close() }
}
async function desktop() {
  for (const first of [true, false]) {
    const app = await _electron.launch({
      args: ['.'], chromiumSandbox: true, timeout: 15000,
      env: { ...env, DISPLAY: process.env.DISPLAY, XAUTHORITY: process.env.XAUTHORITY, DBUS_SESSION_BUS_ADDRESS: process.env.DBUS_SESSION_BUS_ADDRESS },
    })
    try {
      const page = await app.firstWindow()
      await page.getByRole('button', { name: 'Remote Core', exact: true }).click()
      await appearance(page, first)
      assert.equal(await app.evaluate(({ nativeTheme }) => nativeTheme.themeSource), 'dark')
      await page.getByRole('button', { name: 'This computer' }).click()
      await page.getByPlaceholder('Choose a workspace folder').fill(home)
      assert.equal(await page.getByPlaceholder('Choose a workspace folder').inputValue(), home)
    } finally { await app.close() }
  }
}
try {
  const target = process.argv[2]
  assert.ok(['web', 'electron'].includes(target))
  if (target === 'web') await web()
  else await desktop()
  console.log(JSON.stringify({ task: target, verified: true }))
} finally { await rm(home, { force: true, recursive: true }) }
