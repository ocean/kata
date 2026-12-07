import fc from 'fast-check'
import { describe, expect, it } from 'vitest'

import type { KataReachableGraphResponse, KataTaskSummary } from '../kata/types'
import type { KataGraphDepthLimit } from './layout'
import { filterSnapshotGraph } from './snapshot'

const uids = Array.from({ length: 7 }, (_, index) => `issue-${index}`)
const source = uids[0]!

function node(uid: string, status: 'open' | 'closed'): KataTaskSummary {
  return {
    id: 1,
    uid,
    project_id: 7,
    project_uid: 'project-example',
    project_name: 'spoke-project',
    short_id: uid,
    qualified_id: `spoke-project#${uid}`,
    title: uid,
    status,
    metadata: {},
    revision: 1,
    author: 'agent-a',
    created_at: '2026-11-01T00:00:00Z',
    updated_at: '2026-11-01T00:00:00Z',
  }
}

const graph: fc.Arbitrary<KataReachableGraphResponse> = fc
  .record({
    statuses: fc.array(fc.constantFrom<'open' | 'closed'>('open', 'closed'), {
      minLength: uids.length,
      maxLength: uids.length,
    }),
    edges: fc.array(
      fc.record({
        from_uid: fc.constantFrom(...uids),
        to_uid: fc.constantFrom(...uids),
        kind: fc.constantFrom('parent', 'blocks', 'related'),
        layout: fc.boolean(),
      }),
      { maxLength: 12 },
    ),
    refs: fc.array(fc.constantFrom(...uids), { maxLength: 3 }),
  })
  .map(({ statuses, edges, refs }) => ({
    source_uid: source,
    depth: 'full',
    hide_done: false,
    nodes: uids.map((uid, index) => node(uid, statuses[index]!)),
    edges,
    unresolved_refs: refs.map((other) => ({
      uid: `missing-${other}`,
      side: 'to' as const,
      kind: 'blocks' as const,
      other_uid: other,
    })),
    fetched_at: '2026-11-10T12:00:00Z',
  }))

// Shortest undirected hop counts from the source through allowed issues,
// by repeated relaxation.
function hops(snapshot: KataReachableGraphResponse, allowed: (uid: string) => boolean) {
  const distance = new Map<string, number>([[source, 0]])
  for (let round = 0; round < uids.length; round += 1) {
    for (const edge of snapshot.edges) {
      for (const [a, b] of [
        [edge.from_uid, edge.to_uid],
        [edge.to_uid, edge.from_uid],
      ] as const) {
        const through = distance.get(a)
        if (through === undefined || !allowed(b)) continue
        if ((distance.get(b) ?? Infinity) > through + 1) distance.set(b, through + 1)
      }
    }
  }
  return distance
}

describe('reachable graph filter (property)', () => {
  it('keeps exactly the issues within the chosen depth, skipping hidden done work', () => {
    fc.assert(
      fc.property(
        graph,
        fc.constantFrom<KataGraphDepthLimit>('1', '2', '3', 'full'),
        fc.boolean(),
        (snapshot, depth, hideDone) => {
          const filtered = filterSnapshotGraph(snapshot, source, depth, hideDone)
          const closed = new Set(
            snapshot.nodes.filter((item) => item.status === 'closed').map((item) => item.uid),
          )
          const hidden = (uid: string) => hideDone && uid !== source && closed.has(uid)
          const limit = depth === 'full' ? Infinity : Number(depth)
          const distance = hops(snapshot, (uid) => !hidden(uid))
          const expected = uids.filter((uid) => distance.has(uid) && distance.get(uid)! <= limit)
          expect(filtered.nodes.map((item) => item.uid)).toEqual(expected)

          const kept = new Set(expected)
          expect(filtered.edges).toEqual(
            snapshot.edges.filter((edge) => kept.has(edge.from_uid) && kept.has(edge.to_uid)),
          )
          expect(filtered.unresolved_refs).toEqual(
            snapshot.unresolved_refs.filter((ref) => kept.has(ref.other_uid)),
          )
          expect(filtered.depth).toBe(depth)
          expect(filtered.hide_done).toBe(hideDone)
        },
      ),
      { numRuns: 1000 },
    )
  })
})
