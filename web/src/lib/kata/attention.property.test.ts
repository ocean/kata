import fc from 'fast-check'
import { describe, expect, it } from 'vitest'

import { attentionReasons, buildAttentionGroups, type AttentionKind } from './attention'
import type { KataTaskSummary } from './types'

// Notify slots are keyed by the unpadded base64url of the recipient's UTF-8 handle.
function notifyKey(handle: string): string {
  const bytes = new TextEncoder().encode(handle)
  let binary = ''
  for (const byte of bytes) binary += String.fromCharCode(byte)
  return `notify.${btoa(binary).replace(/\+/g, '-').replace(/\//g, '_').replace(/=+$/, '')}`
}

function issue(overrides: Partial<KataTaskSummary>): KataTaskSummary {
  return {
    id: 1,
    uid: 'issue-1',
    project_id: 7,
    project_uid: 'project-example',
    project_name: 'spoke-project',
    short_id: 'abc4',
    qualified_id: 'spoke-project#abc4',
    title: 'Task',
    status: 'open',
    metadata: {},
    revision: 1,
    author: 'agent-a',
    created_at: '2026-11-01T00:00:00Z',
    updated_at: '2026-11-01T00:00:00Z',
    ...overrides,
  }
}

// Handles as people and agents spell them, including non-ASCII ones.
const handle = fc.oneof(
  fc.constantFrom('user-a', 'agent-a', 'agent-b', 'reviewer', 'Zoë', 'ops/team', 'ユーザー'),
  fc.string({ unit: 'grapheme', minLength: 1, maxLength: 12 }),
)

const urgency: AttentionKind[] = ['stuck', 'needs-human', 'request', 'needs-review']

describe('attention requests (property)', () => {
  it('reads a request addressed to any handle, and shows it only in that inbox', () => {
    fc.assert(
      fc.property(
        handle,
        handle,
        fc.constantFrom('Decide', 'Review the plan'),
        (to, reader, text) => {
          fc.pre(to.trim() !== '' && !/[\uD800-\uDFFF]/.test(to) && reader !== 'agent-z')
          const asked = issue({
            metadata: { [notifyKey(to)]: { from: 'agent-z', message: text } },
          })
          // The owner-local browser reads every inbox.
          expect(attentionReasons(asked)).toEqual([
            {
              kind: 'request',
              key: notifyKey(to),
              text: `Request to ${to.trim()} from agent-z: ${text}`,
            },
          ])
          const forReader = attentionReasons(asked, { actor: reader, inbox: reader })
          expect(forReader.length).toBe(reader === to.trim() ? 1 : 0)
        },
      ),
      { numRuns: 500 },
    )
  })
})

describe('attention grouping (property)', () => {
  const signals = fc.record({
    attention: fc.constantFrom(undefined, 'stuck', 'needs-human', 'ok'),
    request: fc.boolean(),
    review: fc.boolean(),
    status: fc.constantFrom<'open' | 'closed'>('open', 'open', 'closed'),
    priority: fc.option(fc.integer({ min: 0, max: 4 }), { nil: undefined }),
    title: fc.constantFrom('Alpha', 'beta', 'Gamma', 'alpha'),
  })
  const issues = fc.array(signals, { maxLength: 12 }).map((all) =>
    all.map((fields, index) =>
      issue({
        uid: `issue-${index}`,
        status: fields.status,
        title: fields.title,
        priority: fields.priority,
        labels: fields.review ? ['needs-review'] : [],
        metadata: {
          ...(fields.attention ? { 'work.attention': fields.attention } : {}),
          ...(fields.request ? { [notifyKey('user-a')]: { message: 'Decide' } } : {}),
        },
      }),
    ),
  )

  it('puts each open issue that needs attention in the group of its most urgent reason', () => {
    fc.assert(
      fc.property(issues, (all) => {
        const groups = buildAttentionGroups(all)
        const placed = groups.flatMap((group) => group.issues.map((item) => item.uid))
        // No issue twice, and only open issues with a reason.
        expect(new Set(placed).size).toBe(placed.length)
        const waiting = all.filter((item) => attentionReasons(item).length > 0)
        expect(placed.sort()).toEqual(waiting.map((item) => item.uid).sort())
        expect(waiting.every((item) => item.status === 'open')).toBe(true)

        // Groups come most urgent first, each reason list too.
        const kinds = groups.map((group) => group.id.replace('attention-', ''))
        expect(kinds).toEqual(urgency.filter((kind) => kinds.includes(kind)))
        for (const group of groups) {
          for (const item of group.issues) {
            const reasons = attentionReasons(item).map((reason) => urgency.indexOf(reason.kind))
            expect(reasons).toEqual([...reasons].sort((a, b) => a - b))
            expect(`attention-${urgency[reasons[0]!]}`).toBe(group.id)
          }
          // Highest priority first (none last), then by title.
          for (let index = 1; index < group.issues.length; index += 1) {
            const before = group.issues[index - 1]!
            const after = group.issues[index]!
            const pb = before.priority ?? Infinity
            const pa = after.priority ?? Infinity
            expect(pb < pa || (pb === pa && before.title.localeCompare(after.title) <= 0)).toBe(
              true,
            )
          }
        }
      }),
      { numRuns: 500 },
    )
  })
})
