import fc from 'fast-check'
import { describe, expect, it } from 'vitest'

import {
  WEEKDAYS,
  formatRRule,
  parseRRule,
  serializeRRule,
  type CommonRule,
  type Ordinal,
  type Weekday,
} from './rrule'

const weekday = fc.constantFrom(...WEEKDAYS)
const ordinal = fc.constantFrom<Ordinal>(-1, 1, 2, 3, 4, 5)
const interval = fc.integer({ min: 1, max: 10_000 })

const untilDate = fc
  .date({
    min: new Date('1970-01-01T00:00:00Z'),
    max: new Date('9999-12-31T00:00:00Z'),
    noInvalidDate: true,
  })
  .map((date) => date.toISOString().slice(0, 10))

const end = fc.option(
  fc.oneof(
    untilDate.map((date) => ({ kind: 'until' as const, date })),
    fc.integer({ min: 1, max: 10_000 }).map((count) => ({ kind: 'count' as const, count })),
  ),
  { nil: undefined },
)

const dayOfMonth = (min: number) =>
  fc.oneof(
    fc.integer({ min, max: 31 }).filter((day) => day !== 0),
    fc.integer({ min: 1, max: 31 }),
  )

const dayInMonth = (lastDay: boolean) =>
  fc.oneof(
    dayOfMonth(lastDay ? -1 : 1).map((day) => ({ kind: 'dayOfMonth' as const, day })),
    fc
      .tuple(ordinal, weekday)
      .map(([ord, day]) => ({ kind: 'nthWeekday' as const, ordinal: ord, weekday: day })),
  )

function withEnd(rule: CommonRule, ending: CommonRule['end']): CommonRule {
  return ending ? { ...rule, end: ending } : rule
}

// Every rule the editor's Common form can build, as parseRRule returns it.
const commonRule: fc.Arbitrary<CommonRule> = fc.oneof(
  fc.tuple(interval, end).map(([n, e]) => withEnd({ freq: 'DAILY', interval: n }, e)),
  fc
    .tuple(interval, fc.subarray([...WEEKDAYS]), end)
    .map(([n, days, e]) =>
      withEnd({ freq: 'WEEKLY', interval: n, ...(days.length ? { byDay: days } : {}) }, e),
    ),
  fc
    .tuple(interval, fc.option(dayInMonth(true), { nil: undefined }), end)
    .map(([n, day, e]) =>
      withEnd({ freq: 'MONTHLY', interval: n, ...(day ? { dayInMonth: day } : {}) }, e),
    ),
  fc
    .tuple(
      interval,
      fc.option(
        fc.tuple(fc.integer({ min: 1, max: 12 }), fc.option(dayInMonth(false), { nil: undefined })),
        { nil: undefined },
      ),
      end,
    )
    .map(([n, month, e]) => {
      const rule: CommonRule = { freq: 'YEARLY', interval: n }
      if (month) {
        rule.byMonth = month[0]
        if (month[1]) rule.dayInMonth = month[1]
      }
      return withEnd(rule, e)
    }),
)

// RRULE-shaped text: known and unknown keys, signed and unsigned numbers,
// weekday tokens with ordinals, dates with and without times.
const value = fc.oneof(
  fc.constantFrom('DAILY', 'WEEKLY', 'MONTHLY', 'YEARLY', 'HOURLY', 'daily', ''),
  fc.integer({ min: -400, max: 400 }).map(String),
  fc.constantFrom('-1', '1', '3', '12', '1MO', '-1FR', '007', '-0', '1.5', 'x'),
  fc.constantFrom('20261231', '20260230', '20261231T120000Z'),
  fc
    .array(fc.tuple(fc.option(fc.integer({ min: -60, max: 60 }), { nil: undefined }), weekday), {
      minLength: 1,
      maxLength: 3,
    })
    .map((days) => days.map(([n, day]) => `${n ?? ''}${day}`).join(',')),
  fc
    .array(fc.integer({ min: -40, max: 40 }), { minLength: 1, maxLength: 3 })
    .map((days) => days.join(',')),
)
const otherKeys = [
  'INTERVAL',
  'COUNT',
  'UNTIL',
  'BYDAY',
  'BYMONTHDAY',
  'BYMONTH',
  'BYHOUR',
  'BYSETPOS',
  'WKST',
  'BYWEEKNO',
  'FOO',
]
// Values people write for each part, valid or nearly so.
function typicalValue(key: string): fc.Arbitrary<string> {
  switch (key) {
    case 'INTERVAL':
    case 'COUNT':
      return fc.constantFrom('1', '2', '10', '007', '0')
    case 'UNTIL':
      return fc.constantFrom('20261231', '20270101T000000Z', '20260230', '2026-12-31')
    case 'BYDAY':
      return fc.constantFrom('MO', 'MO,WE,FR', 'SU,MO', '1MO', '-1FR', '5SU', '6TU', '0MO')
    case 'BYMONTHDAY':
      return fc.constantFrom('1', '15', '31', '-1', '-1', '-2', '1,15', '0', '32')
    case 'BYMONTH':
      return fc.constantFrom('1', '6', '12', '13', '1,6')
    default:
      return fc.constantFrom('1', '-1', 'MO', '9')
  }
}

type Part = readonly [string, string]

// A FREQ and a few distinct parts with typical values, in any order: the
// rules near the line between what the form can and cannot show.
const typicalRuleText = fc
  .tuple(
    fc.constantFrom('DAILY', 'WEEKLY', 'MONTHLY', 'YEARLY'),
    fc.subarray(['INTERVAL', 'COUNT', 'UNTIL', 'BYDAY', 'BYMONTHDAY', 'BYMONTH'], {
      maxLength: 3,
    }),
  )
  .chain(([freq, keys]) =>
    fc
      .tuple(...keys.map((key) => typicalValue(key).map((part): Part => [key, part])))
      .chain((parts) =>
        fc.shuffledSubarray<Part>([['FREQ', freq], ...parts], { minLength: parts.length + 1 }),
      ),
  )
  .map((parts) => parts.map(([key, part]) => `${key}=${part}`).join(';'))

// Mostly one FREQ and distinct other parts, in any order; sometimes no FREQ
// or a repeated part.
const anyRuleText = fc
  .tuple(
    fc.option(fc.constantFrom('DAILY', 'WEEKLY', 'MONTHLY', 'YEARLY', 'HOURLY', 'daily', ''), {
      nil: undefined,
      freq: 10,
    }),
    fc.uniqueArray(
      fc
        .constantFrom(...otherKeys)
        .chain((key) =>
          fc.tuple(fc.constant(key), fc.oneof({ weight: 3, arbitrary: typicalValue(key) }, value)),
        ),
      { selector: ([key]) => key, maxLength: 4 },
    ),
    fc.oneof(
      { weight: 7, arbitrary: fc.constant(undefined) },
      { weight: 1, arbitrary: fc.tuple(fc.constantFrom('FREQ', ...otherKeys), value) },
    ),
  )
  .chain(([freq, parts, repeated]) => {
    const all: Part[] = [...parts]
    if (freq !== undefined) all.push(['FREQ', freq])
    if (repeated) all.push(repeated)
    return fc.shuffledSubarray(all, { minLength: all.length })
  })
  .filter((parts) => parts.length > 0)
  .map((parts) => parts.map(([key, part]) => `${key}=${part}`).join(';'))

const rruleText = fc.oneof({ weight: 3, arbitrary: typicalRuleText }, anyRuleText)

// A rule's parts with numbers written without leading zeros, weekdays in a
// fixed order, and the default INTERVAL=1 filled in.
function partValues(text: string): Record<string, string> {
  const parts: Record<string, string> = { INTERVAL: '1' }
  for (const segment of text.split(';')) {
    const [name, part] = segment.split('=') as [string, string]
    parts[name] = /^-?\d+$/.test(part)
      ? String(Number(part))
      : name === 'BYDAY'
        ? part.split(',').sort().join(',')
        : part
  }
  return parts
}

// What the Common form's controls can show, per frequency. The Yearly form
// has no "last day" control, so only Monthly takes day -1.
function formCanShow(rule: CommonRule): boolean {
  const day = rule.dayInMonth
  const dayOK =
    day === undefined ||
    (day.kind === 'nthWeekday'
      ? [-1, 1, 2, 3, 4, 5].includes(day.ordinal)
      : (day.day >= 1 && day.day <= 31) || (rule.freq === 'MONTHLY' && day.day === -1))
  const endOK =
    rule.end === undefined ||
    rule.end.kind === 'never' ||
    (rule.end.kind === 'count'
      ? Number.isSafeInteger(rule.end.count) && rule.end.count >= 1
      : /^\d{4}-\d{2}-\d{2}$/.test(rule.end.date))
  const shapeOK = {
    DAILY: !rule.byDay && rule.byMonth === undefined && !day,
    WEEKLY: rule.byMonth === undefined && !day,
    MONTHLY: !rule.byDay && rule.byMonth === undefined,
    YEARLY: !rule.byDay && (rule.byMonth !== undefined || !day),
  }[rule.freq]
  return Number.isSafeInteger(rule.interval) && rule.interval >= 1 && dayOK && endOK && shapeOK
}

describe('recurrence rules (property)', () => {
  it('reads back every rule the Common form writes', () => {
    fc.assert(
      fc.property(commonRule, (rule) => {
        const expected = rule.byDay
          ? { ...rule, byDay: WEEKDAYS.filter((day) => rule.byDay!.includes(day)) }
          : rule
        expect(formCanShow(rule)).toBe(true)
        expect(parseRRule(serializeRRule(rule))).toEqual({ kind: 'common', rrule: expected })
      }),
      { numRuns: 1000 },
    )
  })

  it('writes weekdays in week order whatever order they were picked in', () => {
    fc.assert(
      fc.property(
        interval,
        fc.array(weekday, { minLength: 1, maxLength: 7 }),
        (n, days: Weekday[]) => {
          const sorted = [...days].sort((a, b) => WEEKDAYS.indexOf(a) - WEEKDAYS.indexOf(b))
          expect(serializeRRule({ freq: 'WEEKLY', interval: n, byDay: days })).toBe(
            `FREQ=WEEKLY;INTERVAL=${n};BYDAY=${sorted.join(',')}`,
          )
        },
      ),
    )
  })

  it('keeps the text of any rule it cannot show as a form, and rewrites the rest canonically', () => {
    fc.assert(
      fc.property(rruleText, (text) => {
        const parsed = parseRRule(text)
        expect(formatRRule(text)).not.toBe('')
        if (parsed.kind !== 'common') {
          expect(parsed.raw).toBe(text)
          return
        }
        expect(formCanShow(parsed.rrule)).toBe(true)
        // Loading a Common rule into the form and saving it changes only
        // its spelling: the saved text reads back as the same rule.
        const saved = serializeRRule(parsed.rrule)
        expect(parseRRule(saved)).toEqual(parsed)
        expect(formatRRule(saved)).toBe(formatRRule(text))
        // No part of the rule is dropped or changed on the way through the form.
        expect(partValues(saved)).toEqual(partValues(text))
      }),
      { numRuns: 5000 },
    )
  })
})
