import fc from 'fast-check'
import { describe, expect, it } from 'vitest'

import { attentionReasons, webActor, type AttentionViewer } from './attention'
import {
  boardColumnOrder,
  buildBoard,
  columnFor,
  moveTargets,
  planBoardMove,
  type BoardColumnID,
  type BoardMovePlan,
} from './board'
import type { KataTaskSummary } from './types'

const now = new Date('2026-11-10T12:00:00Z')
const pool = Array.from({ length: 12 }, (_, index) => `issue-${index}`)

// Notify slots are keyed by the unpadded base64url of the recipient's handle.
function notifyKey(handle: string): string {
  const bytes = new TextEncoder().encode(handle)
  const base64 = btoa(String.fromCharCode(...bytes))
  return `notify.${base64.replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '')}`
}

const actors = ['user-a', 'agent-a', 'agent-b', webActor]

// The daemon drops trailing zeros from fractional seconds, so the same kind
// of timestamp comes with 0 to 3 fraction digits; some are unreadable.
const timestamp = fc
  .oneof(
    { weight: 9, arbitrary: fc.integer({ min: 0, max: 400_000 }) },
    { weight: 1, arbitrary: fc.constant(-1) },
  )
  .map((offset) => {
    if (offset < 0) return 'not a time'
    const iso = new Date(Date.UTC(2026, 10, 10, 11, 58) + offset * 7).toISOString()
    return iso.replace(/\.?0+Z$/, 'Z')
  })

const notifyRequest = fc.record(
  {
    from: fc.constantFrom(...actors),
    teammate: fc.constantFrom('', 'helper'),
    message: fc.constantFrom('', '  ', 'Decide', 'Check the plan'),
    kind: fc.constantFrom('request', 'reply', 'confirm'),
  },
  { requiredKeys: ['message'] },
)

const metadata = fc
  .record(
    {
      attention: fc.constantFrom('stuck', 'needs-human', 'ok', 'done'),
      attentionMessage: fc.constantFrom('', 'blocked on access'),
      requests: fc.dictionary(fc.constantFrom(...actors, ' user-a '), notifyRequest, {
        maxKeys: 3,
      }),
      junk: fc.constantFrom('notify.!!', 'notify.', 'notify.____'),
    },
    { requiredKeys: [] },
  )
  .map(({ attention, attentionMessage, requests, junk }) => {
    const result: Record<string, unknown> = {}
    if (attention !== undefined) result['work.attention'] = attention
    if (attentionMessage !== undefined) result['work.attention_msg'] = attentionMessage
    for (const [handle, request] of Object.entries(requests ?? {})) {
      result[notifyKey(handle)] = request
    }
    if (junk !== undefined) result[junk] = { message: 'unreadable recipient' }
    return result
  })

const issueArb = fc
  .record(
    {
      uid: fc.constantFrom(...pool),
      parent: fc.option(fc.constantFrom(...pool, 'issue-elsewhere'), { nil: undefined }),
      status: fc.constantFrom<'open' | 'closed'>('open', 'open', 'closed'),
      owner: fc.option(fc.constantFrom(...actors), { nil: undefined }),
      expires: fc.option(
        fc.constantFrom('2026-11-10T11:00:00Z', '2026-11-10T13:00:00Z', 'not a time'),
        { nil: undefined },
      ),
      priority: fc.option(fc.integer({ min: 0, max: 4 }), { nil: undefined }),
      comments: fc.option(fc.integer({ min: 0, max: 3 }), { nil: undefined }),
      labels: fc.subarray(['needs-review', 'backend', 'needs-review-later']),
      metadata,
      updated: timestamp,
      closed: fc.option(timestamp, { nil: undefined }),
    },
    { requiredKeys: ['uid', 'status', 'labels', 'metadata', 'updated'] },
  )
  .map((fields): KataTaskSummary => {
    const issue: KataTaskSummary = {
      id: pool.indexOf(fields.uid) + 1,
      uid: fields.uid,
      project_id: 7,
      project_uid: 'project-example',
      project_name: 'spoke-project',
      short_id: fields.uid,
      qualified_id: `spoke-project#${fields.uid}`,
      title: `Task ${fields.uid}`,
      status: fields.status,
      metadata: fields.metadata as KataTaskSummary['metadata'],
      revision: 3,
      author: 'agent-a',
      labels: fields.labels,
      created_at: '2026-11-01T00:00:00Z',
      updated_at: fields.updated,
    }
    if (fields.parent !== undefined) {
      issue.parent = {
        uid: fields.parent,
        short_id: fields.parent,
        qualified_id: `spoke-project#${fields.parent}`,
      } as KataTaskSummary['parent']
    }
    if (fields.owner !== undefined) issue.owner = fields.owner
    if (fields.expires !== undefined) issue.assignment_expires_on = fields.expires
    if (fields.priority !== undefined) issue.priority = fields.priority
    if (fields.comments !== undefined) issue.comment_count = fields.comments
    if (fields.status === 'closed' && fields.closed !== undefined) issue.closed_at = fields.closed
    return issue
  })

const issues = fc.uniqueArray(issueArb, { selector: (issue) => issue.uid, maxLength: pool.length })

const viewer = fc.option(
  fc.oneof(
    fc.constantFrom(...actors).map((actor): AttentionViewer => ({ actor })),
    fc.constantFrom(...actors).map((actor): AttentionViewer => ({ actor, inbox: actor })),
  ),
  { nil: undefined },
)

const columnID = fc.constantFrom(...boardColumnOrder)

// The column table in the web UI guide: closed is Done; open and waiting on a
// human is Needs attention; open with an owner whose claim has not expired is
// In progress; any other open issue is Open.
function documentedColumn(issue: KataTaskSummary, who: AttentionViewer | undefined): BoardColumnID {
  if (issue.status === 'closed') return 'done'
  if (attentionReasons(issue, who).length > 0) return 'attention'
  const expires = issue.assignment_expires_on
  const live = expires === undefined || Date.parse(expires) > now.getTime()
  return issue.owner && live ? 'in-progress' : 'open'
}

// What the daemon leaves behind once every kata action in a plan succeeds.
function applyPlan(
  issue: KataTaskSummary,
  plan: BoardMovePlan,
  who: AttentionViewer | undefined,
): KataTaskSummary {
  const next: KataTaskSummary = { ...issue, metadata: { ...issue.metadata } }
  if (plan.close) next.status = 'closed'
  if (plan.reopen) next.status = 'open'
  for (const [key, value] of Object.entries(plan.clearAttention?.metadata ?? {})) {
    if (value === null) delete next.metadata[key]
    else next.metadata[key] = value
  }
  const removed = new Set(plan.clearAttention?.removeLabels ?? [])
  next.labels = (issue.labels ?? []).filter((label) => !removed.has(label))
  if (plan.claim) {
    next.owner = who?.actor ?? webActor
    delete next.assignment_expires_on
  }
  if (plan.release) {
    delete next.owner
    delete next.assignment_expires_on
  }
  return next
}

// Unreadable times sort last; otherwise newest first.
function time(value: string): number {
  const parsed = Date.parse(value)
  return Number.isNaN(parsed) ? Number.NEGATIVE_INFINITY : parsed
}

function closedTime(issue: KataTaskSummary): number {
  return time(issue.closed_at ?? issue.updated_at)
}

// The documented card order: priority (none last), most comments, newest update.
function cardsInOrder(a: KataTaskSummary, b: KataTaskSummary): boolean {
  const pa = a.priority ?? Number.POSITIVE_INFINITY
  const pb = b.priority ?? Number.POSITIVE_INFINITY
  if (pa !== pb) return pa < pb
  const ca = a.comment_count ?? 0
  const cb = b.comment_count ?? 0
  if (ca !== cb) return ca > cb
  return time(a.updated_at) >= time(b.updated_at)
}

function doneInOrder(a: KataTaskSummary, b: KataTaskSummary): boolean {
  return closedTime(a) >= closedTime(b)
}

describe('board moves (property)', () => {
  it('lands the card in the column it was dropped on once every action succeeds', () => {
    fc.assert(
      fc.property(issueArb, columnID, viewer, (issue, target, who) => {
        const context = { now, viewer: who }
        const plan = planBoardMove(issue, target, context)
        fc.pre(plan !== undefined)
        const moved = applyPlan(issue, plan, who)
        expect(documentedColumn(moved, who)).toBe(target)
        // Open "releases the owner", expired claims included.
        if (target === 'open') expect(moved.owner).toBeUndefined()
      }),
      { numRuns: 2000 },
    )
  })

  it('offers every column but the current one and Needs attention', () => {
    fc.assert(
      fc.property(issueArb, viewer, (issue, who) => {
        const context = { now, viewer: who }
        const from = documentedColumn(issue, who)
        expect(columnFor(issue, context)).toBe(from)
        expect(moveTargets(issue, context)).toEqual(
          boardColumnOrder.filter((id) => id !== from && id !== 'attention'),
        )
      }),
      { numRuns: 1000 },
    )
  })

  it('clears only requests addressed to the viewer, and only when handling attention', () => {
    fc.assert(
      fc.property(issueArb, columnID, viewer, (issue, target, who) => {
        const context = { now, viewer: who }
        const plan = planBoardMove(issue, target, context)
        fc.pre(plan !== undefined)
        const from = columnFor(issue, context)
        const asOpen = { ...issue, status: 'open' as const }
        const reasons = attentionReasons(asOpen, who)
        if (plan.clearAttention === undefined) {
          // Closing keeps the signals; any other move must not leave them to
          // strand the card in Needs attention.
          if (target !== 'done') {
            expect(from === 'attention' || (from === 'done' && reasons.length > 0)).toBe(false)
          }
          return
        }
        expect(from === 'attention' || from === 'done').toBe(true)
        const viewerKeys = new Set(reasons.flatMap((reason) => (reason.key ? [reason.key] : [])))
        for (const [key, value] of Object.entries(plan.clearAttention.metadata)) {
          if (key.startsWith('notify.')) {
            expect(viewerKeys.has(key)).toBe(true)
            expect(value).toBeNull()
          } else {
            expect(['work.attention', 'work.attention_msg']).toContain(key)
          }
        }
        for (const label of plan.clearAttention.removeLabels) expect(label).toBe('needs-review')
      }),
      { numRuns: 2000 },
    )
  })

  it('claims only for In progress and releases only for Open', () => {
    fc.assert(
      fc.property(issueArb, columnID, viewer, (issue, target, who) => {
        const plan = planBoardMove(issue, target, { now, viewer: who })
        fc.pre(plan !== undefined)
        if (plan.claim) expect(target).toBe('in-progress')
        if (plan.release) {
          expect(target).toBe('open')
          expect(issue.owner).toBeDefined()
        }
        if (plan.close) expect(Object.keys(plan)).toEqual(['close'])
        expect(Boolean(plan.reopen)).toBe(issue.status === 'closed')
      }),
      { numRuns: 1000 },
    )
  })
})

describe('board layout (property)', () => {
  const pending = fc
    .array(fc.tuple(fc.constantFrom(...pool), columnID), { maxLength: 3 })
    .map((entries) => new Map(entries))

  it('shows every issue in exactly the column it belongs to', () => {
    fc.assert(
      fc.property(issues, viewer, pending, (all, who, moves) => {
        const board = buildBoard(all, { now, viewer: who, pending: moves, doneTotal: 0 })
        const placed = board.columns.flatMap((column) =>
          column.issues.map((issue) => [issue.uid, column.id] as const),
        )
        expect(placed.map(([uid]) => uid).sort()).toEqual(all.map((issue) => issue.uid).sort())
        for (const [uid, column] of placed) {
          const issue = all.find((candidate) => candidate.uid === uid)!
          expect(column).toBe(moves.get(uid) ?? documentedColumn(issue, who))
        }
        for (const column of board.columns) {
          expect(column.total).toBe(column.issues.length)
        }
      }),
      { numRuns: 500 },
    )
  })

  it('pages Done by close time and counts what it hides', () => {
    fc.assert(
      fc.property(issues, fc.integer({ min: 0, max: 8 }), (all, doneLimit) => {
        const board = buildBoard(all, { now, doneLimit })
        const done = board.columns.find((column) => column.id === 'done')!
        const closed = all.filter((issue) => issue.status === 'closed')
        expect(done.total).toBe(closed.length)
        expect(done.issues.length).toBe(Math.min(doneLimit, closed.length))
        const shown = new Set(done.issues.map((issue) => issue.uid))
        for (const hidden of closed.filter((issue) => !shown.has(issue.uid))) {
          for (const card of done.issues)
            expect(closedTime(card)).toBeGreaterThanOrEqual(closedTime(hidden))
        }
        const others = board.columns.filter((column) => column.id !== 'done')
        expect(others.reduce((sum, column) => sum + column.total, 0)).toBe(
          all.length - closed.length,
        )
      }),
      { numRuns: 500 },
    )
  })

  it('nests subtasks under a parent in the same column, in card order', () => {
    fc.assert(
      fc.property(issues, viewer, fc.integer({ min: 0, max: 12 }), (all, who, doneLimit) => {
        const board = buildBoard(all, { now, viewer: who, doneLimit })
        for (const column of board.columns) {
          const { issues: cards, depths } = column
          const inColumn = new Set(cards.map((card) => card.uid))
          expect(new Set(depths.keys())).toEqual(inColumn)
          const ordered = column.id === 'done' ? doneInOrder : cardsInOrder
          // Walk the cards as a tree: the open ancestors of each card are
          // the stack of cards above it with smaller depths.
          const stack: KataTaskSummary[] = []
          const lastChild = new Map<string, KataTaskSummary>()
          let lastRoot: KataTaskSummary | undefined
          for (const card of cards) {
            const depth = depths.get(card.uid)!
            expect(depth).toBeLessThanOrEqual(stack.length)
            stack.length = depth
            const parent = stack[depth - 1]
            if (parent) {
              expect(card.parent?.uid).toBe(parent.uid)
              const previous = lastChild.get(parent.uid)
              if (previous) expect(ordered(previous, card)).toBe(true)
              lastChild.set(parent.uid, card)
            } else {
              // A top-level card's parent is elsewhere, or part of a cycle.
              if (card.parent && card.parent.uid !== card.uid && inColumn.has(card.parent.uid)) {
                const chain = new Set<string>()
                let cursor: KataTaskSummary | undefined = card
                while (cursor?.parent && !chain.has(cursor.uid)) {
                  chain.add(cursor.uid)
                  cursor = cards.find((other) => other.uid === cursor!.parent!.uid)
                }
                expect(cursor && chain.has(cursor.uid)).toBe(true)
              } else {
                if (lastRoot) expect(ordered(lastRoot, card)).toBe(true)
                lastRoot = card
              }
            }
            stack.push(card)
          }
        }
      }),
      { numRuns: 500 },
    )
  })
})
