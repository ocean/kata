import { describe, expect, test } from 'vitest'
import serverAcceptance from '../../../../internal/recurrence/testdata/rrule_acceptance.json'
import { parseRRule, serializeRRule } from './rrule'

// The Go test internal/recurrence/acceptance_test.go runs the same file
// through the daemon's validator, so each serverAccepts value is checked
// against rrule-go rather than guessed here.
describe('parseRRule agrees with the server on acceptance', () => {
  test.each(serverAcceptance)('$rule → serverAccepts=$serverAccepts', ({ rule, serverAccepts }) => {
    const parsed = parseRRule(rule)
    if (serverAccepts) expect(parsed.kind).not.toBe('invalid')
    else expect(parsed.kind).toBe('invalid')
  })
})

describe('parseRRule keeps rules the form cannot represent exactly as raw text', () => {
  test.each([
    'FREQ=DAILY;INTERVAL=9007199254740993',
    'FREQ=DAILY;COUNT=9007199254740993',
    'FREQ=DAILY;INTERVAL=0',
    'FREQ=DAILY;COUNT=0',
    'FREQ=DAILY;COUNT=-1',
    'FREQ=MONTHLY;BYDAY=0MO',
    'FREQ=YEARLY;BYEASTER=0',
    'FREQ=DAILY;FREQ=WEEKLY',
    ' FREQ=DAILY ',
    'RRULE:FREQ=DAILY',
    'FREQ=DAILY;DTSTART=20240101',
    'DTSTART:20240101T090000Z\nRRULE:FREQ=DAILY',
  ])('%j is advanced', (rule) => {
    expect(parseRRule(rule)).toMatchObject({ kind: 'advanced', raw: rule })
  })
})

describe('parseRRule reads explicit plus signs into the Common form', () => {
  test.each([
    ['FREQ=MONTHLY;BYDAY=+1MO', { kind: 'nthWeekday', ordinal: 1, weekday: 'MO' }],
    ['FREQ=MONTHLY;BYMONTHDAY=+5', { kind: 'dayOfMonth', day: 5 }],
  ])('%s', (rule, dayInMonth) => {
    expect(parseRRule(rule)).toEqual({
      kind: 'common',
      rrule: { freq: 'MONTHLY', interval: 1, dayInMonth },
    })
  })

  test('INTERVAL and COUNT', () => {
    expect(parseRRule('FREQ=DAILY;INTERVAL=+2;COUNT=+3')).toEqual({
      kind: 'common',
      rrule: { freq: 'DAILY', interval: 2, end: { kind: 'count', count: 3 } },
    })
  })
})

describe('a Common form value the server cannot store is invalid', () => {
  test('an interval too large for a 64-bit integer', () => {
    const rule = serializeRRule({ freq: 'DAILY', interval: 1e21 })
    expect(parseRRule(rule).kind).toBe('invalid')
  })
})
