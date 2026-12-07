import fc from 'fast-check'
import { describe, expect, it } from 'vitest'

import {
  compareKataTasks,
  sortKataTasks,
  toggleKataTaskSort,
  KATA_TASK_NATURAL_DIRECTION,
  type KataTaskSort,
  type KataTaskSortKey,
} from './sort'
import type { KataTaskSummary } from './types'

const keys: KataTaskSortKey[] = ['priority', 'title', 'updated', 'owner', 'id', 'due']

const sortChoice: fc.Arbitrary<KataTaskSort> = fc.record({
  key: fc.constantFrom(...keys),
  direction: fc.constantFrom('asc', 'desc'),
})

const taskArb = fc
  .record({
    uid: fc.constantFrom('a', 'b', 'c', 'd', 'e', 'f', 'g', 'h'),
    title: fc.constantFrom('Alpha', 'alpha', 'Älpha', 'beta', 'Beta 2', 'beta 10', ''),
    priority: fc.option(fc.integer({ min: 0, max: 4 }), { nil: undefined }),
    owner: fc.option(fc.constantFrom('', 'user-a', 'User-A', 'agent-b'), { nil: undefined }),
    short: fc.constantFrom('a2', 'a10', 'b1'),
    project: fc.constantFrom('spoke-project', 'hub-project'),
    updated: fc.constantFrom(
      '2026-11-10T12:00:00Z',
      '2026-11-10T12:00:00.5Z',
      '2026-11-10T12:00:00.25Z',
      '2026-11-09T08:00:00Z',
      'not a time',
    ),
    deadline: fc.option(fc.constantFrom('2026-11-01', '2026-12-24', '2027-01-05'), {
      nil: undefined,
    }),
  })
  .map(
    (fields): KataTaskSummary => ({
      id: 1,
      uid: `issue-${fields.uid}`,
      project_id: 1,
      project_uid: `uid-${fields.project}`,
      project_name: fields.project,
      short_id: fields.short,
      qualified_id: `${fields.project}#${fields.short}`,
      title: fields.title,
      status: 'open',
      metadata: {},
      revision: 1,
      author: 'user-a',
      created_at: '2026-11-01T00:00:00Z',
      updated_at: fields.updated,
      ...(fields.priority === undefined ? {} : { priority: fields.priority }),
      ...(fields.owner === undefined ? {} : { owner: fields.owner }),
      ...(fields.deadline === undefined ? {} : { deadline_on_date: fields.deadline }),
    }),
  )

const tasks = fc.uniqueArray(taskArb, { selector: (task) => task.uid, maxLength: 8 })

const sign = (value: number) => Math.sign(value) || 0

// Whether a task has no value for the sort key, which always sorts last.
function missing(task: KataTaskSummary, key: KataTaskSortKey): boolean {
  if (key === 'priority') return task.priority === undefined
  if (key === 'owner') return !task.owner
  if (key === 'due') return !task.deadline_on_date
  return false
}

// Plain readings of the keys whose order is obvious: priority number,
// update time (unreadable times are the oldest), deadline date.
const reference: Partial<Record<KataTaskSortKey, (task: KataTaskSummary) => number | string>> = {
  priority: (task) => task.priority!,
  updated: (task) => {
    const time = Date.parse(task.updated_at)
    return Number.isNaN(time) ? -Infinity : time
  },
  due: (task) => task.deadline_on_date!,
}

describe('task sorting (property)', () => {
  it('compares tasks as a total order', () => {
    fc.assert(
      fc.property(taskArb, taskArb, taskArb, sortChoice, (a, b, c, sort) => {
        fc.pre(a.uid !== b.uid && b.uid !== c.uid && a.uid !== c.uid)
        const ab = sign(compareKataTasks(a, b, sort))
        expect(ab).not.toBe(0)
        expect(sign(compareKataTasks(b, a, sort))).toBe(-ab)
        if (ab < 0 && sign(compareKataTasks(b, c, sort)) < 0) {
          expect(sign(compareKataTasks(a, c, sort))).toBe(-1)
        }
      }),
      { numRuns: 2000 },
    )
  })

  it('sorts the same tasks into the same order whatever order they arrive in', () => {
    fc.assert(
      fc.property(
        tasks.chain((all) =>
          fc.tuple(fc.constant(all), fc.shuffledSubarray(all, { minLength: all.length })),
        ),
        sortChoice,
        ([all, shuffled], sort) => {
          const sorted = sortKataTasks(all, sort)
          expect(sortKataTasks(shuffled, sort).map((task) => task.uid)).toEqual(
            sorted.map((task) => task.uid),
          )
          expect(sorted.map((task) => task.uid).sort()).toEqual(all.map((task) => task.uid).sort())
        },
      ),
      { numRuns: 500 },
    )
  })

  it('keeps tasks without a value last in either direction, and flips the rest', () => {
    fc.assert(
      fc.property(tasks, fc.constantFrom(...keys), (all, key) => {
        const ascending = sortKataTasks(all, { key, direction: 'asc' })
        const descending = sortKataTasks(all, { key, direction: 'desc' })
        for (const order of [ascending, descending]) {
          const firstMissing = order.findIndex((task) => missing(task, key))
          if (firstMissing >= 0) {
            expect(order.slice(firstMissing).every((task) => missing(task, key))).toBe(true)
          }
        }
        // Where the key's values differ, the lower one leads ascending and
        // trails descending.
        const value = reference[key]
        if (!value) return
        for (const a of all) {
          for (const b of all) {
            if (missing(a, key) || missing(b, key) || !(value(a) < value(b))) continue
            expect(ascending.indexOf(a)).toBeLessThan(ascending.indexOf(b))
            expect(descending.indexOf(b)).toBeLessThan(descending.indexOf(a))
          }
        }
      }),
      { numRuns: 500 },
    )
  })

  it('starts a new key in its natural direction and flips the current one', () => {
    fc.assert(
      fc.property(sortChoice, fc.constantFrom(...keys), (current, key) => {
        const next = toggleKataTaskSort(current, key)
        expect(next.key).toBe(key)
        expect(next.direction).toBe(
          current.key === key
            ? current.direction === 'asc'
              ? 'desc'
              : 'asc'
            : KATA_TASK_NATURAL_DIRECTION[key],
        )
      }),
    )
  })
})
