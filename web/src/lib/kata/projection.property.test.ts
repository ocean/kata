import fc from 'fast-check'
import { describe, expect, it } from 'vitest'

import type { UISnapshot } from '../state/snapshot'
import { normalizeKataUISnapshot } from './projection'

type WireIssue = NonNullable<UISnapshot['collection']>[number]
type WireLink = NonNullable<UISnapshot['collection_links']>[number]

// Issues 0-5 are in the loaded list; 6-7 are linked from it but not loaded.
const all = Array.from({ length: 8 }, (_, index) => index)
const loaded = (index: number) => index < 6
const uid = (index: number) => `issue-${index}`
const qualified = (index: number) => `spoke-project#t${index}`

function wireIssue(index: number, status: 'open' | 'closed'): WireIssue {
  return {
    id: index + 1,
    uid: uid(index),
    project_id: 7,
    project_uid: 'project-example',
    project_name: 'spoke-project',
    short_id: `t${index}`,
    qualified_id: qualified(index),
    title: `Task ${index}`,
    body: '',
    status,
    metadata: {},
    revision: 1,
    content_revision: 0,
    author: 'agent-a',
    labels: [],
    created_at: '2026-11-01T09:00:00Z',
    updated_at: '2026-11-01T12:00:00Z',
  }
}

function wireLink(
  from: number,
  to: number,
  type: string,
  status: (index: number) => string,
): WireLink {
  return {
    id: from * 10 + to,
    from_issue_id: from + 1,
    from_issue_uid: uid(from),
    from_qualified_id: qualified(from),
    from_status: status(from),
    to_issue_id: to + 1,
    to_issue_uid: uid(to),
    to_qualified_id: qualified(to),
    to_status: status(to),
    type,
    author: 'agent-a',
    created_at: '2026-11-01T12:00:00Z',
  } as WireLink
}

// Kata's own rules: one parent per issue, no self links, one link per pair
// and kind. Every link touches a loaded issue.
const graph = fc
  .record({
    statuses: fc.array(fc.constantFrom<'open' | 'closed'>('open', 'closed'), {
      minLength: all.length,
      maxLength: all.length,
    }),
    parents: fc.array(fc.option(fc.constantFrom(...all), { nil: undefined }), {
      minLength: all.length,
      maxLength: all.length,
    }),
    blocks: fc.uniqueArray(fc.tuple(fc.constantFrom(...all), fc.constantFrom(...all)), {
      selector: ([from, to]) => `${from}>${to}`,
      maxLength: 10,
    }),
    related: fc.uniqueArray(fc.tuple(fc.constantFrom(...all), fc.constantFrom(...all)), {
      selector: ([a, b]) => `${Math.min(a, b)}~${Math.max(a, b)}`,
      maxLength: 6,
    }),
  })
  .map(({ statuses, parents, blocks, related }) => {
    const touches = (a: number, b: number) => a !== b && (loaded(a) || loaded(b))
    return {
      statuses,
      parents: parents.map((parent, child) =>
        parent !== undefined && touches(child, parent) ? parent : undefined,
      ),
      blocks: blocks.filter(([from, to]) => touches(from, to)),
      related: related.filter(([a, b]) => touches(a, b)),
    }
  })

describe('snapshot relationships (property)', () => {
  it('gives every loaded issue the parent, subtask counts, blockers and relations its links name', () => {
    fc.assert(
      fc.property(
        graph,
        fc.array(fc.nat(), { minLength: 32, maxLength: 32 }),
        ({ statuses, parents, blocks, related }, order) => {
          const status = (index: number) => statuses[index]!
          const links: WireLink[] = [
            ...parents.flatMap((parent, child) =>
              parent === undefined ? [] : [wireLink(child, parent, 'parent', status)],
            ),
            ...blocks.map(([from, to]) => wireLink(from, to, 'blocks', status)),
            ...related.map(([a, b]) => wireLink(a, b, 'related', status)),
          ]
          // The daemon sends links in no particular order.
          const shuffled = links
            .map((link, index) => ({ link, key: order[index % order.length]! }))
            .sort((a, b) => a.key - b.key)
            .map(({ link }) => link)
          const wire = {
            contract_version: '2',
            cursor: 1,
            capabilities: { writable: true, updates: 'sse', actor_policy: 'identity' },
            origin: 'https://daemon.example',
            origin_stable: true,
            catalog: [],
            collection: all.filter(loaded).map((index) => wireIssue(index, status(index))),
            collection_links: shuffled,
          } as unknown as UISnapshot

          const projected = normalizeKataUISnapshot(wire, '2026-11-10T12:00:00Z')
          expect(projected.issues.map((issue) => issue.uid)).toEqual(all.filter(loaded).map(uid))

          const sortedUIDs = (indexes: number[]) => indexes.map(uid).sort()
          for (const issue of projected.issues) {
            const self = all.find((index) => uid(index) === issue.uid)!
            const parent = parents[self]
            expect(issue.parent?.uid).toBe(parent === undefined ? undefined : uid(parent))
            if (parent !== undefined) expect(issue.parent_short_id).toBe(`t${parent}`)

            const children = all.filter((child) => parents[child] === self)
            const openChildren = children.filter((child) => status(child) === 'open')
            expect(issue.child_counts?.total ?? 0).toBe(children.length)
            expect(issue.child_counts?.open ?? 0).toBe(openChildren.length)

            const blockers = blocks.filter(([, to]) => to === self).map(([from]) => from)
            const blocked = blocks.filter(([from]) => from === self).map(([, to]) => to)
            expect(issue.blocks!.map((peer) => peer.uid).sort()).toEqual(sortedUIDs(blocked))
            expect(issue.blocked_by!.map((peer) => peer.uid).sort()).toEqual(sortedUIDs(blockers))
            expect(issue.open_blocked_by!.map((peer) => peer.qualified_id).sort()).toEqual(
              blockers
                .filter((from) => status(from) === 'open')
                .map(qualified)
                .sort(),
            )

            const relatives = related.flatMap(([a, b]) =>
              a === self ? [b] : b === self ? [a] : [],
            )
            expect(issue.related!.map((peer) => peer.uid).sort()).toEqual(sortedUIDs(relatives))
          }
        },
      ),
      { numRuns: 500 },
    )
  })
})
