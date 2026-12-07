import fc from 'fast-check'
import { describe, expect, it } from 'vitest'

import { relativeTime, shortDate, validISODate } from './dates'

const months = ['Jan', 'Feb', 'Mar', 'Apr', 'May', 'Jun', 'Jul', 'Aug', 'Sep', 'Oct', 'Nov', 'Dec']

// The Gregorian calendar, written out.
function daysIn(year: number, month: number): number {
  if (month === 2) return (year % 4 === 0 && year % 100 !== 0) || year % 400 === 0 ? 29 : 28
  return [4, 6, 9, 11].includes(month) ? 30 : 31
}

const pad = (value: number, width: number) => String(value).padStart(width, '0')

const dateParts = fc.record({
  year: fc.integer({ min: 1000, max: 9999 }),
  month: fc.integer({ min: 0, max: 13 }),
  day: fc.integer({ min: 0, max: 32 }),
})

describe('dates (property)', () => {
  it('accepts exactly the YYYY-MM-DD dates on the calendar', () => {
    fc.assert(
      fc.property(dateParts, ({ year, month, day }) => {
        const real = month >= 1 && month <= 12 && day >= 1 && day <= daysIn(year, month)
        expect(validISODate(`${pad(year, 4)}-${pad(month, 2)}-${pad(day, 2)}`)).toBe(real)
      }),
      { numRuns: 2000 },
    )
  })

  it('rejects anything not written as YYYY-MM-DD', () => {
    fc.assert(
      fc.property(
        fc.oneof(
          fc.string(),
          // A real date with something around it, as metadata sometimes holds.
          fc
            .tuple(fc.string({ maxLength: 3 }), fc.string({ maxLength: 3 }))
            .map(([before, after]) => `${before}2026-02-28${after}`),
        ),
        (text) => {
          fc.pre(!/^\d{4}-\d{2}-\d{2}$/.test(text))
          expect(validISODate(text)).toBe(false)
        },
      ),
    )
  })

  it('writes a date as month and day, adding the year only outside this year', () => {
    fc.assert(
      fc.property(
        dateParts.filter(({ month, day }) => month >= 1 && month <= 12 && day >= 1 && day <= 31),
        fc.integer({ min: 1000, max: 9999 }),
        fc.constantFrom('', 'T09:30:00Z'),
        ({ year, month, day }, thisYear, time) => {
          const now = new Date(thisYear, 5, 15)
          const text = `${pad(year, 4)}-${pad(month, 2)}-${pad(day, 2)}${time}`
          const monthDay = `${months[month - 1]} ${day}`
          expect(shortDate(text, now)).toBe(
            year === thisYear ? monthDay : `${monthDay} '${pad(year % 100, 2)}`,
          )
        },
      ),
    )
  })

  it('shortens recent times to now, minutes, hours or days, and older ones to a date', () => {
    const now = new Date('2026-11-10T12:00:00Z')
    const minute = 60
    const hour = 60 * minute
    const day = 24 * hour
    fc.assert(
      fc.property(
        fc.oneof(
          fc.integer({ min: 0, max: 2 * minute }),
          fc.integer({ min: 0, max: 2 * hour }),
          fc.integer({ min: 0, max: 2 * day }),
          fc.integer({ min: 0, max: 60 * day }),
        ),
        (elapsed) => {
          const label = relativeTime(new Date(now.getTime() - elapsed * 1000).toISOString(), now)
          const count = Number.parseInt(label, 10)
          // Away from where one unit hands over to the next, the label is the
          // elapsed time in the largest unit that fits, rounded.
          if (elapsed < 44) expect(label).toBe('now')
          else if (elapsed >= 90 && elapsed < 59 * minute) {
            expect(label).toMatch(/^\d+m$/)
            expect(Math.abs(count - elapsed / minute)).toBeLessThanOrEqual(0.5)
          } else if (elapsed >= 90 * minute && elapsed < 23 * hour) {
            expect(label).toMatch(/^\d+h$/)
            expect(Math.abs(count - elapsed / hour)).toBeLessThanOrEqual(0.5 + 1 / 60)
          } else if (elapsed >= 36 * hour && elapsed < 6 * day) {
            expect(label).toMatch(/^\d+d$/)
            expect(Math.abs(count - elapsed / day)).toBeLessThanOrEqual(0.5 + 1 / 24)
          } else if (elapsed >= 7 * day) {
            expect(label).toMatch(/^[A-Z][a-z]{2} \d{1,2}$/)
          }
        },
      ),
      { numRuns: 2000 },
    )
  })
})
