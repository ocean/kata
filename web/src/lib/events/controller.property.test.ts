import fc from 'fast-check'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import { InvalidationController, ReconnectBackoff } from './controller'

// The snapshot refresh the controller drives: each call waits until the
// test settles it as accepted, refused, or thrown.
interface RefreshCall {
  full: boolean
  step: number
  fromResume: boolean
  settle?: ((outcome: boolean | 'throw') => void) | undefined
  outcome?: boolean | 'throw'
}

interface Model {
  step: number
  /** Last frame, refresh, refreshAll or reconnect. */
  lastInvalidation: number
  /** Last pause or stop. */
  lastHalt: number
  /** Last stop, which also drops a pending full refresh. */
  lastStop: number
  /** Last sync.reset_required, refreshAll or reconnect. */
  lastReset: number
  lastResume: number
}

interface Real {
  controller: InvalidationController
  calls: RefreshCall[]
  inFlight: () => RefreshCall[]
}

type Command = fc.AsyncCommand<Model, Real>

async function flush(): Promise<void> {
  await vi.advanceTimersByTimeAsync(0)
}

function invalidate(model: Model, reset: boolean): void {
  model.step += 1
  model.lastInvalidation = model.step
  if (reset) model.lastReset = model.step
}

// and none after a pause or stop unless something asked for one, or resumed, since.
// and none after a pause or stop unless something asked for one since.
function checkStarts(model: Model, real: Real, before: number): void {
  for (const call of real.calls.slice(before)) {
    call.step = model.step
    if (call.fromResume) continue
    expect(Math.max(model.lastInvalidation, model.lastResume)).toBeGreaterThan(model.lastHalt)
    expect(real.inFlight().filter((other) => !other.fromResume).length).toBeLessThanOrEqual(1)
  }
}

function command(name: string, act: (model: Model, real: Real) => void | Promise<void>): Command {
  return {
    check: () => true,
    async run(model, real) {
      const before = real.calls.length
      await act(model, real)
      await flush()
      checkStarts(model, real, before)
    },
    toString: () => name,
  }
}

const commands = [
  fc.boolean().map((reset) =>
    command(reset ? 'frame(sync.reset_required)' : 'frame(issue.updated)', (model, real) => {
      invalidate(model, reset)
      real.controller.frame({
        id: String(model.step),
        event: reset ? 'sync.reset_required' : 'issue.updated',
        data: '{}',
      })
    }),
  ),
  fc.constant(
    command('refresh', (model, real) => {
      invalidate(model, false)
      real.controller.refresh()
    }),
  ),
  fc.constant(
    command('refreshAll', (model, real) => {
      invalidate(model, true)
      real.controller.refreshAll()
    }),
  ),
  fc.constant(
    command('reconnect', (model, real) => {
      invalidate(model, true)
      real.controller.reconnect()
    }),
  ),
  fc.constant(
    command('pause', (model, real) => {
      model.step += 1
      model.lastHalt = model.step
      real.controller.pause()
    }),
  ),
  fc.constant(
    command('stop', (model, real) => {
      model.step += 1
      model.lastHalt = model.step
      model.lastStop = model.step
      real.controller.stop()
    }),
  ),
  fc.constant(
    command('resume', (model, real) => {
      model.step += 1
      model.lastResume = model.step
      void real.controller.resume()
    }),
  ),
  fc.constantFrom<boolean | 'throw'>(true, true, false, 'throw').map((outcome) =>
    command(`settle(${String(outcome)})`, (_model, real) => {
      real.inFlight()[0]?.settle?.(outcome)
    }),
  ),
  fc.constantFrom(1, 999, 1000, 30_000).map((ms) =>
    command(`advance(${ms})`, async () => {
      await vi.advanceTimersByTimeAsync(ms)
    }),
  ),
]

describe('live update invalidations (property)', () => {
  beforeEach(() => vi.useFakeTimers())
  afterEach(() => vi.useRealTimers())

  it('never loses an invalidation or a reset, and never refreshes twice at once', async () => {
    await fc.assert(
      fc.asyncProperty(fc.commands(commands, { maxCommands: 40 }), async (cmds) => {
        vi.clearAllTimers()
        const calls: RefreshCall[] = []
        let resuming = false
        const controller = new InvalidationController(
          (full) =>
            new Promise<boolean>((resolve, reject) => {
              const call: RefreshCall = { full, step: 0, fromResume: resuming }
              call.settle = (outcome) => {
                call.outcome = outcome
                call.settle = undefined
                if (outcome === 'throw') reject(new Error('daemon unavailable'))
                else resolve(outcome)
              }
              calls.push(call)
            }),
        )
        const originalResume = controller.resume.bind(controller)
        controller.resume = () => {
          resuming = true
          try {
            return originalResume()
          } finally {
            resuming = false
          }
        }
        const real: Real = {
          controller,
          calls,
          inFlight: () => calls.filter((call) => call.settle !== undefined),
        }
        const model: Model = {
          step: 0,
          lastInvalidation: 0,
          lastHalt: 0,
          lastStop: 0,
          lastReset: 0,
          lastResume: 0,
        }
        await fc.asyncModelRun(() => ({ model, real }), cmds)

        // Let the daemon answer everything from here on, and wait out any
        // retry backoff.
        for (let round = 0; round < 50; round += 1) {
          const before = calls.length
          for (const call of real.inFlight()) call.settle?.(true)
          await vi.advanceTimersByTimeAsync(31_000)
          checkStarts(model, real, before)
        }
        expect(real.inFlight()).toEqual([])

        const accepted = calls.filter((call) => call.outcome === true && !call.fromResume)
        if (model.lastInvalidation > model.lastHalt) {
          // The last change anyone signalled is in a refresh that started after it.
          expect(accepted.some((call) => call.step >= model.lastInvalidation)).toBe(true)
          if (model.lastReset > model.lastStop) {
            // A reset is answered by a full refresh started after it,
            // unless a resume already answered it.
            const answered = calls.some(
              (call) => call.outcome === true && call.full && call.step >= model.lastReset,
            )
            expect(answered).toBe(true)
          }
        }
        controller.stop()
      }),
      { numRuns: 1000 },
    )
  })
})

describe('reconnect backoff (property)', () => {
  it('doubles from one second up to thirty after each unproductive connection', () => {
    fc.assert(
      fc.property(fc.array(fc.boolean(), { maxLength: 30 }), (outcomes) => {
        const backoff = new ReconnectBackoff()
        let expected = 1000
        for (const productive of outcomes) {
          if (productive) expected = 1000
          const delay = backoff.afterDisconnect(productive)
          expect(delay).toBe(expected)
          expected = productive ? 1000 : Math.min(expected * 2, 30_000)
        }
      }),
    )
  })
})
