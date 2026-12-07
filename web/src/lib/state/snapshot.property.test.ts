import fc from 'fast-check'
import { describe, expect, it } from 'vitest'

import { AuthenticationRequiredError } from '../auth/session'
import {
  SnapshotController,
  type SnapshotRequestOptions,
  type SnapshotResponse,
  type SnapshotAuthority,
} from './snapshot'

// Two lists; in each, the list alone or with one of two issues selected.
interface Intent {
  list: 'list-a' | 'list-b'
  selected?: 'issue-1' | 'issue-2'
}

interface Snapshot extends SnapshotAuthority {
  /** The intent key this snapshot was served for. */
  servedFor: string
  /** Which request served it, to tell responses apart. */
  request: number
}

const key = (intent: Intent) => `${intent.list}/${intent.selected ?? ''}`

interface Pending {
  id: number
  intent: Intent
  options: SnapshotRequestOptions
  resolve: (response: SnapshotResponse<Snapshot>) => void
  reject: (error: unknown) => void
  done: boolean
}

interface Model {
  /** The request of the newest load since the last clear or mark, if any. */
  latest: number | undefined
  /** Key of the snapshot last accepted with a 200 since the last clear. */
  acceptedKey: string | undefined
  /** Snapshots responses handed back so far. */
  served: Map<number, Snapshot>
}

interface Real {
  controller: SnapshotController<Intent, Snapshot>
  pending: Pending[]
}

type Command = fc.AsyncCommand<Model, Real>

async function flush(): Promise<void> {
  for (let i = 0; i < 5; i += 1) await Promise.resolve()
}

function checkState(model: Model, real: Real, previous: Snapshot | undefined): void {
  const state = real.controller.state
  if (state.snapshot !== previous && state.snapshot !== undefined) {
    // Only the newest load's own response can replace what is shown.
    expect(state.snapshot.request).toBe(model.latest)
    expect(model.served.get(state.snapshot.request)).toBe(state.snapshot)
  }
  if (state.snapshot !== undefined && state.intent !== undefined) {
    // The shown snapshot is the one served for the shown intent.
    expect(state.snapshot.servedFor).toBe(key(state.intent))
  }
  const newest = real.pending.find((request) => request.id === model.latest)
  if (newest?.done && !state.loading && state.error === undefined) {
    // A finished load without an error shows what it asked for.
    expect(state.intent && key(state.intent)).toBe(key(newest.intent))
  }
  if (state.canMutate) {
    expect(state.snapshot?.capabilities.writable).toBe(true)
    expect(state.stale).toBe(false)
    expect(state.error).toBeUndefined()
    expect(state.authenticationRequired).toBe(false)
    const latest = real.pending.find((request) => request.id === model.latest)
    if (latest && !latest.done) {
      // Writes stay allowed during a load only when it revalidates or
      // reselects within the list that is shown.
      expect(latest.intent.list).toBe(state.intent?.list)
      expect(latest.options.full).toBe(false)
    }
  }
}

function command(
  name: string,
  act: (model: Model, real: Real) => void | Promise<void>,
  canRun: (real: Real) => boolean = () => true,
): Command {
  return {
    check: () => true,
    async run(model, real) {
      if (!canRun(real)) return
      const previous = real.controller.state.snapshot
      await act(model, real)
      await flush()
      checkState(model, real, previous)
    },
    toString: () => name,
  }
}

const intent: fc.Arbitrary<Intent> = fc
  .tuple(
    fc.constantFrom<Intent['list']>('list-a', 'list-b'),
    fc.constantFrom<Intent['selected']>(undefined, 'issue-1', 'issue-2'),
  )
  .map(([list, selected]) => (selected ? { list, selected } : { list }))

type Answer =
  | { kind: 'ok'; writable: boolean; cursor: number }
  | { kind: 'not-modified' }
  | { kind: 'fail'; authentication: boolean }

const answer: fc.Arbitrary<Answer> = fc.oneof(
  fc.record({ kind: fc.constant('ok' as const), writable: fc.boolean(), cursor: fc.nat(50) }),
  fc.constant({ kind: 'not-modified' as const }),
  fc.record({ kind: fc.constant('fail' as const), authentication: fc.boolean() }),
)

const someCommands = [
  fc.tuple(intent, fc.boolean()).map(([requested, full]) =>
    command(`load(${key(requested)}${full ? ', full' : ''})`, (model, real) => {
      const before = real.pending.length
      void real.controller.load(requested, { full })
      const sent = real.pending[before]!
      model.latest = sent.id
      // An entity tag is only ever offered for the list it came from.
      if (sent.options.etag !== undefined) {
        expect(key(sent.intent)).toBe(model.acceptedKey)
        expect(sent.options.full).toBe(false)
      }
    }),
  ),
  fc.tuple(fc.nat(), answer).map(([pick, response]) =>
    command(
      `answer(${pick}, ${JSON.stringify(response)})`,
      (model, real) => {
        const open = real.pending.filter((request) => !request.done)
        // Mostly answer a load still in flight; sometimes one already superseded.
        const live = open.filter((request) => !request.options.signal.aborted)
        const pool = live.length > 0 && pick % 3 !== 0 ? live : open
        const request = pool[pick % pool.length]!
        request.done = true
        if (response.kind === 'ok') {
          const snapshot: Snapshot = {
            servedFor: key(request.intent),
            request: request.id,
            cursor: response.cursor,
            capabilities: { writable: response.writable, updates: 'sse' },
          }
          model.served.set(request.id, snapshot)
          if (request.id === model.latest) model.acceptedKey = key(request.intent)
          request.resolve({ status: 200, etag: `"etag-${request.id}"`, snapshot })
        } else if (response.kind === 'not-modified') {
          request.resolve({ status: 304, etag: `"etag-${request.id}"` })
        } else {
          request.reject(
            response.authentication
              ? new AuthenticationRequiredError('Sign in again')
              : new Error('Snapshot unavailable'),
          )
        }
      },
      (real) => real.pending.some((request) => !request.done),
    ),
  ),
  fc.constant(
    command('clear', (model, real) => {
      model.latest = undefined
      model.acceptedKey = undefined
      real.controller.clear()
    }),
  ),
  fc.constant(
    command('markFailure', (model, real) => {
      model.latest = undefined
      real.controller.markFailure()
    }),
  ),
  fc.constant(
    command('markAuthenticationRequired', (model, real) => {
      model.latest = undefined
      real.controller.markAuthenticationRequired()
    }),
  ),
]

// Loads and answers come up more often than clears and marks.
const commands = [someCommands[0]!, someCommands[1]!, someCommands[1]!, ...someCommands]

describe('snapshot authority (property)', () => {
  it('shows only the newest load and allows writes only on what it shows', async () => {
    await fc.assert(
      fc.asyncProperty(fc.commands(commands, { maxCommands: 30, size: 'large' }), async (cmds) => {
        const pending: Pending[] = []
        const controller = new SnapshotController<Intent, Snapshot>(
          (requested, options) =>
            new Promise((resolve, reject) => {
              pending.push({
                id: pending.length + 1,
                intent: requested,
                options,
                resolve,
                reject,
                done: false,
              })
            }),
          key,
          (accepted, requested) => accepted.list === requested.list,
        )
        const model: Model = { latest: undefined, acceptedKey: undefined, served: new Map() }
        await fc.asyncModelRun(() => ({ model, real: { controller, pending } }), cmds)
      }),
      { numRuns: 2000 },
    )
  })
})
