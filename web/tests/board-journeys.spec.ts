import type { Page } from '@playwright/test'

import {
  expect,
  test,
  type BrowserCredentials,
  type KataFixture,
  type SeededIssue,
} from './fixtures'

// End-to-end journeys through the board, driven the way a person uses it:
// menus, drags, the completion form, the keyboard, reloads, and a second
// writer (an agent) changing issues while the board is open.

test.use({ trace: 'off' })

interface IssueState {
  uid: string
  status: string
  closed_reason?: string
  owner?: string
  metadata: Record<string, unknown>
}

async function issueState(
  page: Page,
  kata: KataFixture,
  credentials: BrowserCredentials,
  uid: string,
): Promise<IssueState> {
  const snapshot = await kata.snapshot(page, credentials, 'view=all-open&status=all')
  const issue = (snapshot.collection as IssueState[]).find((candidate) => candidate.uid === uid)
  expect(issue).toBeDefined()
  return issue!
}

function column(page: Page, name: string) {
  return page.getByRole('region', { name: new RegExp(`^${name},`) })
}

function card(page: Page, columnName: string, title: string) {
  return column(page, columnName).getByRole('button', { name: title, exact: true })
}

async function openBoard(page: Page, kata: KataFixture): Promise<void> {
  await page.goto(`${kata.origin}/kata?scope=${kata.projectUID}&layout=board`)
  await expect(column(page, 'Open')).toBeVisible()
}

async function closeThroughAPI(
  page: Page,
  kata: KataFixture,
  credentials: BrowserCredentials,
  issue: SeededIssue,
  reason: 'done' | 'wontfix',
): Promise<void> {
  const body =
    reason === 'done'
      ? {
          actor: 'agent-a',
          reason,
          message: 'Finished the seeded task; the generated checks pass.',
          evidence: [{ type: 'test', command: 'make test' }],
        }
      : {
          actor: 'agent-a',
          reason,
          message:
            'No longer planned: the team dropped this from the roadmap, so it is closed as won’t do.',
        }
  const response = await kata.request(
    page,
    credentials,
    'POST',
    `/api/v1/projects/${issue.project_id}/issues/${issue.uid}/actions/close`,
    body,
  )
  expect(response.ok(), await response.text()).toBe(true)
}

test('closing a card as Won’t do from its menu labels it in Closed', async ({ page, kata }) => {
  const credentials = await kata.launch(page)
  const issue = await kata.seedIssue(page, credentials, { title: 'Port the old exporter' })
  await openBoard(page, kata)

  await page.getByRole('button', { name: `Actions for ${issue.title}` }).click()
  await page.getByRole('menuitem', { name: 'Move to Closed' }).click()
  const dialog = page.getByRole('dialog', { name: 'Complete task' })
  await dialog.getByRole('radio', { name: /^Won't do/ }).check()
  await dialog.getByRole('button', { name: 'Complete' }).click()

  const closed = card(page, 'Closed', issue.title)
  await expect(closed).toBeVisible()
  await expect(closed.locator('..')).toContainText("Won't do")
  await expect
    .poll(async () => (await issueState(page, kata, credentials, issue.uid)).closed_reason)
    .toBe('wontfix')
})

test('dragging a card onto Closed asks for evidence, then labels it Done', async ({
  page,
  kata,
}) => {
  const credentials = await kata.launch(page)
  const issue = await kata.seedIssue(page, credentials, { title: 'Write the importer tests' })
  await openBoard(page, kata)

  await card(page, 'Open', issue.title).dragTo(column(page, 'Closed'))
  const dialog = page.getByRole('dialog', { name: 'Complete task' })
  await expect(dialog).toBeVisible()
  const complete = dialog.getByRole('button', { name: 'Complete' })
  await dialog
    .getByRole('textbox', { name: /Completion note/ })
    .fill('Added importer tests for every file layout; the suite passes.')
  await dialog.getByRole('textbox', { name: 'Evidence value' }).fill('make test')
  await expect(complete).toBeEnabled()
  await complete.click()

  const closed = card(page, 'Closed', issue.title)
  await expect(closed).toBeVisible()
  await expect(closed.locator('..')).toContainText('Done')
  await expect
    .poll(async () => (await issueState(page, kata, credentials, issue.uid)).closed_reason)
    .toBe('done')
})

test('cancelling the completion form leaves the card open where it was', async ({ page, kata }) => {
  const credentials = await kata.launch(page)
  const issue = await kata.seedIssue(page, credentials, { title: 'Draft the release notes' })
  await openBoard(page, kata)

  await card(page, 'Open', issue.title).dragTo(column(page, 'Closed'))
  const dialog = page.getByRole('dialog', { name: 'Complete task' })
  await dialog.getByRole('button', { name: 'Cancel' }).click()

  await expect(dialog).toBeHidden()
  await expect(card(page, 'Open', issue.title)).toBeVisible()
  await expect(card(page, 'Closed', issue.title)).toHaveCount(0)
  expect((await issueState(page, kata, credentials, issue.uid)).status).toBe('open')
})

test('a Won’t do card dragged back to Open reopens and drops its reason', async ({
  page,
  kata,
}) => {
  const credentials = await kata.launch(page)
  const issue = await kata.seedIssue(page, credentials, { title: 'Revisit the sync design' })
  await closeThroughAPI(page, kata, credentials, issue, 'wontfix')
  await openBoard(page, kata)
  await expect(card(page, 'Closed', issue.title).locator('..')).toContainText("Won't do")

  await card(page, 'Closed', issue.title).dragTo(column(page, 'Open'))

  const reopened = card(page, 'Open', issue.title)
  await expect(reopened).toBeVisible()
  await expect(reopened.locator('..')).not.toContainText("Won't do")
  await expect
    .poll(async () => (await issueState(page, kata, credentials, issue.uid)).status)
    .toBe('open')
})

test('an agent closing a task moves its card to Closed with the reason, live', async ({
  page,
  kata,
}) => {
  const credentials = await kata.launch(page)
  const issue = await kata.seedIssue(page, credentials, { title: 'Index the archive' })
  await openBoard(page, kata)
  await expect(card(page, 'Open', issue.title)).toBeVisible()

  // Another writer closes it while the board is open; no reload.
  await closeThroughAPI(page, kata, credentials, issue, 'done')

  await expect(card(page, 'Closed', issue.title)).toBeVisible()
  await expect(card(page, 'Closed', issue.title).locator('..')).toContainText('Done')
  await expect(card(page, 'Open', issue.title)).toHaveCount(0)
})

test('an agent asking for a human moves its card to Needs attention, live', async ({
  page,
  kata,
}) => {
  const credentials = await kata.launch(page)
  const issue = await kata.seedIssue(page, credentials, { title: 'Choose the cache size' })
  await openBoard(page, kata)
  await expect(card(page, 'Open', issue.title)).toBeVisible()

  const response = await kata.request(
    page,
    credentials,
    'POST',
    `/api/v1/projects/${issue.project_id}/issues/${issue.uid}/metadata`,
    {
      actor: 'agent-a',
      patch: { 'work.attention': 'needs-human', 'work.attention_msg': 'Pick 1 GB or 4 GB' },
    },
  )
  expect(response.ok(), await response.text()).toBe(true)

  const waiting = card(page, 'Needs attention', issue.title)
  await expect(waiting).toBeVisible()
  await expect(waiting.locator('..')).toContainText('Pick 1 GB or 4 GB')
})

test('the board keeps its layout and a collapsed Closed column across a reload', async ({
  page,
  kata,
}) => {
  const credentials = await kata.launch(page)
  const issue = await kata.seedIssue(page, credentials, { title: 'Retire the beta flag' })
  await closeThroughAPI(page, kata, credentials, issue, 'done')
  await openBoard(page, kata)

  await page.getByRole('button', { name: 'Collapse Closed' }).click()
  await expect(page.getByRole('button', { name: 'Expand Closed' })).toBeVisible()
  await page.reload()

  await expect(column(page, 'Open')).toBeVisible()
  await expect(page).toHaveURL(/layout=board/)
  await expect(page.getByRole('button', { name: 'Expand Closed' })).toBeVisible()
  await page.getByRole('button', { name: 'Expand Closed' }).click()
  await expect(card(page, 'Closed', issue.title)).toBeVisible()
})

test('Closed shows the newest 30 closed cards and loads the rest on Show more', async ({
  page,
  kata,
}) => {
  test.setTimeout(120_000)
  const credentials = await kata.launch(page)
  const titles: string[] = []
  for (let index = 1; index <= 33; index++) {
    const title = `Closed task ${String(index).padStart(2, '0')}`
    titles.push(title)
    const issue = await kata.seedIssue(page, credentials, { title })
    await closeThroughAPI(page, kata, credentials, issue, index % 3 === 0 ? 'wontfix' : 'done')
  }
  await openBoard(page, kata)

  const closed = column(page, 'Closed')
  await expect(closed).toHaveAccessibleName(/^Closed, 33 cards/)
  // Newest first: the last three closed are shown, the first three are not yet.
  await expect(card(page, 'Closed', 'Closed task 33')).toBeVisible()
  await expect(card(page, 'Closed', 'Closed task 01')).toHaveCount(0)
  await closed.getByRole('button', { name: /^Show (\d+ )?more/ }).click()
  await expect(card(page, 'Closed', 'Closed task 01')).toBeVisible()
  for (const title of titles) await expect(card(page, 'Closed', title)).toHaveCount(1)
})

test('a keyboard user can open a card, read it, and get back to the same card', async ({
  page,
  kata,
}) => {
  const credentials = await kata.launch(page)
  const issue = await kata.seedIssue(page, credentials, {
    title: 'Document the import format',
    body: 'Describe each field the importer accepts.',
  })
  await openBoard(page, kata)

  await card(page, 'Open', issue.title).focus()
  await page.keyboard.press('Enter')
  await expect(page.getByText('Describe each field the importer accepts.')).toBeVisible()
  await page.keyboard.press('Escape')

  await expect(page.getByText('Describe each field the importer accepts.')).toBeHidden()
  await expect(card(page, 'Open', issue.title)).toBeFocused()
})
