import fc from 'fast-check'
import { describe, expect, it } from 'vitest'

import { validUID } from './router'
import { createULID } from './ulid'

// Every millisecond a 48-bit ULID timestamp can hold.
const time = fc.integer({ min: 0, max: 2 ** 48 - 1 })

describe('ULIDs (property)', () => {
  it('creates IDs the router accepts as issue and project UIDs', () => {
    fc.assert(
      fc.property(time, (at) => {
        expect(validUID(createULID(at))).toBe(true)
      }),
      { numRuns: 1000 },
    )
  })

  it('sorts IDs from different milliseconds in time order', () => {
    fc.assert(
      fc.property(time, time, (a, b) => {
        fc.pre(a !== b)
        const [earlier, later] = a < b ? [a, b] : [b, a]
        expect(createULID(earlier) < createULID(later)).toBe(true)
      }),
      { numRuns: 1000 },
    )
  })
})
