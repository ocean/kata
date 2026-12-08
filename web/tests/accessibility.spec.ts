import AxeBuilder from '@axe-core/playwright'
import type { Locator } from '@playwright/test'

import { expect, test } from './fixtures'

test.use({ trace: 'off' })

const WCAG_AA_TAGS = ['wcag2a', 'wcag2aa', 'wcag21a', 'wcag21aa', 'wcag22aa', 'best-practice']

test('standalone shell preserves the Forge base typography and header geometry', async ({
  page,
  kata,
}) => {
  await page.setViewportSize({ width: 1440, height: 800 })
  await kata.launch(page)

  const shell = await page.locator('.sidebar-header').evaluate((element) => {
    const style = getComputedStyle(element)
    return { boxSizing: style.boxSizing, height: element.getBoundingClientRect().height }
  })
  expect(shell).toEqual({ boxSizing: 'border-box', height: 48 })
  await expect(page.locator('body')).toHaveCSS('font-size', '13px')
})

test('standalone issue table retains its own vertical scroll plane', async ({ page, kata }) => {
  await page.setViewportSize({ width: 1100, height: 600 })
  const credentials = await kata.launch(page)
  await Promise.all(
    Array.from({ length: 32 }, (_, index) =>
      kata.seedIssue(page, credentials, { title: `Scrollable example task ${index + 1}` }),
    ),
  )
  await page.goto(`${kata.origin}/kata?view=all-open`)

  const tableBody = page.locator('.table-body')
  await expect(tableBody.getByRole('button', { name: /Scrollable example task/ })).toHaveCount(32)
  const dimensions = await tableBody.evaluate((element) => ({
    clientHeight: element.clientHeight,
    scrollHeight: element.scrollHeight,
  }))
  expect(dimensions.scrollHeight).toBeGreaterThan(dimensions.clientHeight)

  await tableBody.evaluate((element) => {
    element.scrollTop = element.scrollHeight
  })
  await expect.poll(() => tableBody.evaluate((element) => element.scrollTop)).toBeGreaterThan(0)
})

// Give each full-page audit its own test deadline.
for (const view of ['desktop editor', 'responsive editor']) {
  test(`${view} stays axe-clean`, async ({ page, kata }) => {
    const credentials = await kata.launch(page)
    const issue = await kata.seedIssue(page, credentials, {
      title: 'Accessible example task',
      body: 'Accessible content',
    })
    await page.goto(`${kata.origin}/kata?issue=${issue.uid}`)

    await expect(page.getByRole('button', { name: 'Switch daemon' })).toHaveCount(0)
    await expect(page.getByRole('button', { name: 'Open workspace' })).toHaveCount(0)
    await expect(page.getByRole('dialog', { name: 'Command palette' })).toHaveCount(0)
    await expect(page.getByRole('region', { name: 'Task detail' })).toBeVisible()
    await expect(page.getByRole('heading', { level: 1 })).toHaveCount(1)

    await page.getByRole('button', { name: 'Edit title' }).click()
    await expect(page.getByRole('textbox', { name: 'Edit title' })).toBeFocused()
    await page.getByRole('textbox', { name: 'Edit title' }).press('Escape')

    if (view === 'responsive editor') {
      await page.setViewportSize({ width: 390, height: 844 })
      await expect(page.getByRole('region', { name: 'Task detail' })).toBeVisible()
    }

    const results = await new AxeBuilder({ page }).analyze()
    expect(results.violations).toEqual([])
  })
}

test('dark read-only detail actions keep a dark Kit UI surface', async ({ page, kata }) => {
  await page.emulateMedia({ colorScheme: 'dark' })
  await page.route('**/api/v1/ui/snapshot?*', async (route) => {
    const response = await route.fetch()
    const snapshot = (await response.json()) as {
      capabilities: { writable: boolean; updates: string }
    }
    snapshot.capabilities = { writable: false, updates: 'poll' }
    await route.fulfill({ response, json: snapshot })
  })

  const credentials = await kata.launch(page)
  const issue = await kata.seedIssue(page, credentials, { title: 'Dark theme example task' })
  await page.goto(`${kata.origin}/kata?issue=${issue.uid}`)

  const action = page.getByRole('button', { name: 'Complete…' })
  await expect(action).toBeDisabled()
  await expect(action).toHaveClass(/kit-button/)
  const appearance = await action.evaluate((element) => {
    const style = getComputedStyle(element)
    return { background: style.backgroundColor, foreground: style.color }
  })

  expect(relativeLuminance(appearance.background)).toBeLessThan(0.05)
  expect(relativeLuminance(appearance.foreground)).toBeGreaterThan(
    relativeLuminance(appearance.background),
  )
})

test('dark accent-filled editor controls keep AA text contrast', async ({ page, kata }) => {
  await page.emulateMedia({ colorScheme: 'dark' })
  const credentials = await kata.launch(page)
  const issue = await kata.seedIssue(page, credentials, {
    title: 'Dark accent example task',
    body: 'Accent content',
  })
  await page.goto(`${kata.origin}/kata?issue=${issue.uid}`)

  await page.getByRole('button', { name: 'Edit description' }).first().click()
  await page.getByRole('textbox', { name: 'Edit description' }).fill('Changed accent content')
  const save = page.getByRole('button', { name: 'Save', exact: true })
  await expect(save).toBeEnabled()
  expect(await textContrast(save)).toBeGreaterThanOrEqual(4.5)
  await page.getByRole('button', { name: 'Cancel', exact: true }).click()

  await page.getByRole('button', { name: 'Repeats…' }).click()
  const pressed = page.getByRole('dialog').locator('[aria-pressed="true"]')
  await expect(pressed.first()).toBeVisible()
  for (const control of await pressed.all()) {
    expect(await textContrast(control)).toBeGreaterThanOrEqual(4.5)
  }
})

for (const colorScheme of ['light', 'dark'] as const) {
  test(`${colorScheme} list rows stay axe-clean while a P0 or P1 row is selected or focused`, async ({
    page,
    kata,
  }) => {
    await page.emulateMedia({ colorScheme })
    await page.setViewportSize({ width: 1440, height: 900 })
    const credentials = await kata.launch(page)
    const urgent = await kata.seedIssue(page, credentials, { title: 'Urgent example', priority: 0 })
    const high = await kata.seedIssue(page, credentials, { title: 'High example', priority: 1 })

    for (const issue of [urgent, high]) {
      await page.goto(`${kata.origin}/kata?view=all-open&issue=${issue.uid}`)
      const row = page.getByRole('button', { name: new RegExp(`^${issue.title}`) })
      await expect(row).toHaveClass(/selected/)
      expect((await new AxeBuilder({ page }).withTags(WCAG_AA_TAGS).analyze()).violations).toEqual(
        [],
      )

      await page.keyboard.press('Shift')
      await row.focus()
      await expect(row).toBeFocused()
      expect((await new AxeBuilder({ page }).withTags(WCAG_AA_TAGS).analyze()).violations).toEqual(
        [],
      )
    }
  })

  test(`${colorScheme} task graph stays axe-clean`, async ({ page, kata }) => {
    await page.emulateMedia({ colorScheme })
    const credentials = await kata.launch(page)
    const parent = await kata.seedIssue(page, credentials, { title: 'Graph parent', priority: 1 })
    const child = await kata.seedIssue(page, credentials, { title: 'Graph child', priority: 0 })
    const link = await kata.request(
      page,
      credentials,
      'POST',
      `/api/v1/projects/${kata.projectID}/issues/${child.short_id}/links`,
      { actor: 'user-a', type: 'parent', to_ref: parent.short_id },
    )
    expect(link.ok()).toBe(true)
    await page.goto(`${kata.origin}/kata?issue=${parent.uid}&graph=1`)
    const graph = page.getByRole('region', { name: 'Reachable task graph' })
    await expect(graph.getByRole('button', { name: /Graph child/ })).toBeVisible()

    expect((await new AxeBuilder({ page }).withTags(WCAG_AA_TAGS).analyze()).violations).toEqual([])
  })
}

test('an open board card menu stays axe-clean', async ({ page, kata }) => {
  const credentials = await kata.launch(page)
  await kata.seedIssue(page, credentials, {
    title: 'Menu example task',
    owner: 'user-b',
    priority: 0,
    metadata: { 'work.attention': 'needs-human', 'work.attention_msg': 'Choose a window.' },
  })
  await kata.seedIssue(page, credentials, { title: 'Unowned example task' })
  await page.goto(`${kata.origin}/kata?scope=${kata.projectUID}&layout=board`)
  await page.getByRole('button', { name: 'Actions for Menu example task' }).click()
  await expect(page.getByRole('menu')).toBeVisible()

  // Axe's defaults leave out the WCAG 2.2 target-size rule, so ask for it.
  const results = await new AxeBuilder({ page }).withTags(WCAG_AA_TAGS).analyze()
  expect(results.violations).toEqual([])
})

test('the daemon switcher menu holds only content a menu allows', async ({ page, kata }) => {
  await kata.launch(page)
  await page.getByRole('button', { name: /^Switch Kata daemon/ }).click()
  await expect(page.getByRole('menu', { name: /^Configured Kata daemons/ })).toBeVisible()

  // Its Off chips fail contrast in Kit UI itself, so check the menu's structure here.
  const results = await new AxeBuilder({ page })
    .withRules([
      'aria-allowed-role',
      'aria-required-children',
      'aria-required-parent',
      'definition-list',
      'dlitem',
      'list',
    ])
    .analyze()
  expect(results.violations).toEqual([])
})

test('phone Settings keeps one heading level per step', async ({ page, kata }) => {
  await page.setViewportSize({ width: 390, height: 844 })
  await kata.launch(page)
  await page.goto(`${kata.origin}/kata?view=settings`)
  await expect(page.getByRole('tab', { name: 'General' })).toBeVisible()

  const results = await new AxeBuilder({ page }).withRules(['heading-order']).analyze()
  expect(results.violations).toEqual([])
})

test('keyboard focus on a list row and its graph shortcut draws an outline', async ({
  page,
  kata,
}) => {
  await page.setViewportSize({ width: 1440, height: 900 })
  const credentials = await kata.launch(page)
  await kata.seedIssue(page, credentials, { title: 'First focus example' })
  await kata.seedIssue(page, credentials, { title: 'Second focus example' })
  await page.goto(`${kata.origin}/kata?view=all-open`)

  const first = page.getByRole('button', { name: /^First focus example/ })
  const second = page.getByRole('button', { name: /^Second focus example/ })
  await first.focus()
  await page.keyboard.press('ArrowDown')
  const focusedRow = (await second.evaluate((el) => el === document.activeElement)) ? second : first
  await expect(focusedRow).toBeFocused()
  expect(await outlineOf(focusedRow)).toEqual({ style: 'solid', visible: true })
  // The short ID shown on focus must not paint over the ring.
  const ringCovered = await focusedRow.evaluate((row) => {
    const overlay = row.parentElement!.querySelector('.id-hover')!.getBoundingClientRect()
    const top = row.getBoundingClientRect().top + 1
    const hit = document.elementFromPoint(overlay.left + overlay.width / 2, top)
    return hit !== row && !row.contains(hit)
  })
  expect(ringCovered).toBe(false)

  const graphAction = page.getByRole('button', { name: 'Open reachable graph' }).first()
  await page.keyboard.press('Shift')
  await graphAction.focus()
  await expect(graphAction).toBeFocused()
  expect(await outlineOf(graphAction)).toEqual({ style: 'solid', visible: true })
})

async function outlineOf(control: Locator): Promise<{ style: string; visible: boolean }> {
  return control.evaluate((element) => {
    const style = getComputedStyle(element)
    return {
      style: style.outlineStyle,
      visible: element.matches(':focus-visible') && parseFloat(style.outlineWidth) >= 2,
    }
  })
}

async function textContrast(control: Locator): Promise<number> {
  const colors = await control.evaluate((element) => {
    const style = getComputedStyle(element)
    return { foreground: style.color, background: style.backgroundColor }
  })
  const [lighter, darker] = [
    relativeLuminance(colors.foreground),
    relativeLuminance(colors.background),
  ].sort((a, b) => b - a)
  return (lighter! + 0.05) / (darker! + 0.05)
}

function relativeLuminance(cssColor: string): number {
  const channels = cssColor
    .match(/[\d.]+/g)
    ?.slice(0, 3)
    .map(Number)
  if (!channels || channels.length !== 3) throw new Error(`unsupported CSS color: ${cssColor}`)
  const linear = channels.map((channel) => {
    const value = channel / 255
    return value <= 0.04045 ? value / 12.92 : ((value + 0.055) / 1.055) ** 2.4
  })
  return 0.2126 * linear[0]! + 0.7152 * linear[1]! + 0.0722 * linear[2]!
}
