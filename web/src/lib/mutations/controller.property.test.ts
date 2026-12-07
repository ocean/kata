import fc from 'fast-check'
import { describe, expect, it } from 'vitest'

import { AuthenticationRequiredError } from '../auth/session'
import { MutationController, type MutationResult } from './controller'

// What a write can come back with: any status, with or without a body, or
// a transport failure.
type Outcome =
  | { kind: 'response'; status: number; data: unknown }
  | { kind: 'throw'; authentication: boolean }

const outcome: fc.Arbitrary<Outcome> = fc.oneof(
  fc.record({
    kind: fc.constant('response' as const),
    status: fc.oneof(
      fc.constantFrom(200, 201, 204, 400, 401, 403, 404, 409, 412, 422, 500, 502, 503),
      fc.integer({ min: 100, max: 599 }),
    ),
    data: fc.oneof(
      fc.constant(undefined),
      fc.constant({}),
      fc.record({ issue: fc.record({ revision: fc.nat() }) }),
      fc.record({
        error: fc.record({
          code: fc.constantFrom('revision_conflict', 'project_archived', 'validation'),
          detail: fc.string(),
        }),
      }),
      fc.record({ code: fc.string(), message: fc.string() }),
      fc.string(),
    ),
  }),
  fc.record({ kind: fc.constant('throw' as const), authentication: fc.boolean() }),
)

function perform(result: Outcome): () => Promise<MutationResult> {
  return async () => {
    if (result.kind === 'throw') {
      throw result.authentication
        ? new AuthenticationRequiredError('Sign in again')
        : new TypeError('Failed to fetch')
    }
    return { status: result.status, data: result.data, headers: new Headers() }
  }
}

function succeeded(result: Outcome): result is Outcome & { kind: 'response' } {
  return (
    result.kind === 'response' &&
    result.status >= 200 &&
    result.status < 300 &&
    result.data !== undefined
  )
}

describe('mutations (property)', () => {
  it('returns the saved data on success and keeps the draft on every failure', async () => {
    await fc.assert(
      fc.asyncProperty(outcome, fc.boolean(), fc.string(), async (result, canMutate, draft) => {
        let refreshes = 0
        let sent = 0
        const controller = new MutationController({
          authority: () => ({ canMutate, actorPolicy: 'identity' }),
          refresh: async () => {
            refreshes += 1
            return true
          },
        })
        const returned = await controller.execute({ draft }, () => {
          sent += 1
          return perform(result)()
        })
        if (!canMutate) {
          // A stale or read-only view never reaches the daemon.
          expect(sent).toBe(0)
          expect(returned).toBe(false)
          expect(controller.state).toEqual({ kind: 'blocked', draft })
          return
        }
        expect(sent).toBe(1)
        if (succeeded(result)) {
          expect(returned).toBe(result.data)
          expect(controller.state).toEqual({ kind: 'idle' })
          // The board and list show what was saved.
          expect(refreshes).toBe(1)
        } else {
          expect(returned).toBe(false)
          expect(controller.state.kind).not.toBe('idle')
          expect(controller.state.kind).not.toBe('pending')
          expect('draft' in controller.state && controller.state.draft).toBe(draft)
        }
      }),
      { numRuns: 1000 },
    )
  })

  it('sends a create at most until the daemon first accepts it', async () => {
    await fc.assert(
      fc.asyncProperty(
        fc.array(fc.tuple(fc.constantFrom('create-a', 'create-b', 'create-c'), outcome), {
          maxLength: 20,
        }),
        async (attempts) => {
          const controller = new MutationController({
            authority: () => ({ canMutate: true, actorPolicy: 'identity' }),
            refresh: async () => true,
          })
          // Reference: the first accepted body for each key.
          const committed = new Map<string, unknown>()
          for (const [createKey, result] of attempts) {
            let sent = false
            const returned = await controller.execute({ createKey, draft: createKey }, () => {
              sent = true
              return perform(result)()
            })
            if (committed.has(createKey)) {
              expect(sent).toBe(false)
              expect(returned).toBe(committed.get(createKey))
            } else {
              expect(sent).toBe(true)
              if (succeeded(result)) committed.set(createKey, result.data)
            }
          }
        },
      ),
    )
  })
})
