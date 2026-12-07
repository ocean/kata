// Parse/serialize RRULE strings into a Common/Advanced/Invalid tri-state.
// The classification rule of thumb:
//   Invalid  = Kata (rrule-go) would reject the string
//   Advanced = Kata accepts but the Common form cannot represent it
//   Common   = Kata accepts and every part is form-representable
// The frontend MUST NOT reject any RRULE the server accepts.

export type Weekday = 'MO' | 'TU' | 'WE' | 'TH' | 'FR' | 'SA' | 'SU'

export const WEEKDAYS: readonly Weekday[] = ['MO', 'TU', 'WE', 'TH', 'FR', 'SA', 'SU']

// Ordinal positions for the "nth weekday of the month" pattern: -1
// means "last", 1..5 means "first..fifth". 0 is intentionally excluded
// — rrule-go reads 0MO as every Monday, and the formatter relies on this to render
// "the 1st Monday" without a defensive fallback for ORDINAL[0].
export type Ordinal = -1 | 1 | 2 | 3 | 4 | 5

export type CommonRule = {
  freq: 'DAILY' | 'WEEKLY' | 'MONTHLY' | 'YEARLY'
  interval: number
  byDay?: Weekday[]
  byMonth?: number
  dayInMonth?:
    | { kind: 'dayOfMonth'; day: number }
    | { kind: 'nthWeekday'; ordinal: Ordinal; weekday: Weekday }
  end?: { kind: 'never' } | { kind: 'until'; date: string } | { kind: 'count'; count: number }
}

export type ParseResult =
  | { kind: 'common'; rrule: CommonRule }
  | { kind: 'advanced'; raw: string; reason?: string }
  | { kind: 'invalid'; raw: string; error: string }

const COMMON_FREQS = new Set(['DAILY', 'WEEKLY', 'MONTHLY', 'YEARLY'])
const SUBDAILY_FREQS = new Set(['HOURLY', 'MINUTELY', 'SECONDLY'])
const ALL_FREQS = new Set([...COMMON_FREQS, ...SUBDAILY_FREQS])

// Keys that rrule-go accepts but the Common form cannot represent. Any
// rule that includes one of these is Advanced even if FREQ is in
// COMMON_FREQS. BYEASTER is an rrule-go extension, and DTSTART inside
// the rule is parsed but replaced by the recurrence's own start date.
const ADVANCED_ONLY_KEYS = [
  'BYHOUR',
  'BYMINUTE',
  'BYSECOND',
  'BYSETPOS',
  'BYWEEKNO',
  'BYYEARDAY',
  'BYEASTER',
  'WKST',
  'DTSTART',
] as const

export function parseRRule(input: string): ParseResult {
  const server = parseLikeServer(input)
  if (!server.ok) return invalid(input, server.error)
  if (server.reshaped !== null) return { kind: 'advanced', raw: input, reason: server.reshaped }
  const parts = server.parts

  // parseLikeServer guarantees FREQ is present and known.
  const freqStr = parts.get('FREQ')!
  if (!COMMON_FREQS.has(freqStr)) {
    return { kind: 'advanced', raw: input }
  }

  for (const key of ADVANCED_ONLY_KEYS) {
    if (parts.has(key)) return { kind: 'advanced', raw: input, reason: `contains ${key}` }
  }

  // The server reads INTERVAL and COUNT as 64-bit integers and treats
  // INTERVAL=0 as 1 and COUNT<=0 as unlimited. The form holds a
  // positive JavaScript number, so only values it represents exactly
  // become Common; the rest keep their raw text.
  const interval = formNumber(parts.get('INTERVAL') ?? '1')
  if (interval === null) {
    return { kind: 'advanced', raw: input, reason: 'INTERVAL outside Common-mode range' }
  }
  const countRaw = parts.get('COUNT')
  const count = countRaw === undefined ? undefined : formNumber(countRaw)
  if (count === null) {
    return { kind: 'advanced', raw: input, reason: 'COUNT outside Common-mode range' }
  }
  const untilRaw = parts.get('UNTIL')
  const byDayRaw = parts.get('BYDAY')
  const byMonthDayRaw = parts.get('BYMONTHDAY')
  const byMonthRaw = parts.get('BYMONTH')

  const common: CommonRule = {
    freq: freqStr as CommonRule['freq'],
    interval,
  }

  const endResult = applyEndCondition(common, count, untilRaw, input)
  if (endResult !== null) return endResult

  // Any combination of BYMONTHDAY and BYDAY is too rich for the form.
  if (byDayRaw !== undefined && byMonthDayRaw !== undefined) {
    return { kind: 'advanced', raw: input, reason: 'BYDAY combined with BYMONTHDAY' }
  }

  return classifyByFreq(common, { byDayRaw, byMonthDayRaw, byMonthRaw, raw: input })
}

type FreqInputs = {
  byDayRaw: string | undefined
  byMonthDayRaw: string | undefined
  byMonthRaw: string | undefined
  raw: string
}

// Dispatches to the per-FREQ classifier. The classifier either mutates
// `common` and returns null (caller wraps as Common) or returns a
// terminal ParseResult (Advanced or Invalid).
function classifyByFreq(common: CommonRule, in_: FreqInputs): ParseResult {
  let result: ParseResult | null
  switch (common.freq) {
    case 'DAILY':
      result = classifyDaily(in_)
      break
    case 'WEEKLY':
      result = classifyWeekly(common, in_)
      break
    case 'MONTHLY':
      result = classifyMonthly(common, in_)
      break
    case 'YEARLY':
      result = classifyYearly(common, in_)
      break
  }
  return result ?? { kind: 'common', rrule: common }
}

// DAILY accepts only FREQ + INTERVAL + end. Anything else is Advanced.
function classifyDaily(in_: FreqInputs): ParseResult | null {
  if (
    in_.byDayRaw !== undefined ||
    in_.byMonthDayRaw !== undefined ||
    in_.byMonthRaw !== undefined
  ) {
    return { kind: 'advanced', raw: in_.raw }
  }
  return null
}

function classifyWeekly(common: CommonRule, in_: FreqInputs): ParseResult | null {
  if (in_.byMonthDayRaw !== undefined || in_.byMonthRaw !== undefined) {
    return { kind: 'advanced', raw: in_.raw }
  }
  if (in_.byDayRaw !== undefined) {
    const days = parseByDayPlain(in_.byDayRaw)
    if (days === null) {
      return { kind: 'advanced', raw: in_.raw, reason: 'WEEKLY BYDAY uses ordinals' }
    }
    common.byDay = sortWeekdays(days)
  }
  return null
}

function classifyMonthly(common: CommonRule, in_: FreqInputs): ParseResult | null {
  if (in_.byMonthRaw !== undefined) {
    return { kind: 'advanced', raw: in_.raw, reason: 'BYMONTH on non-YEARLY FREQ' }
  }
  if (in_.byMonthDayRaw !== undefined) {
    return applyByMonthDay(common, in_.byMonthDayRaw, in_.raw)
  }
  if (in_.byDayRaw !== undefined) {
    return applyNthWeekday(common, in_.byDayRaw, in_.raw, 'MONTHLY BYDAY without ordinal')
  }
  return null
}

function classifyYearly(common: CommonRule, in_: FreqInputs): ParseResult | null {
  if (in_.byMonthRaw === undefined) {
    // YEARLY without BYMONTH but with day-in-month parts isn't a
    // shape the form models ("the 15th of every month each year").
    if (in_.byMonthDayRaw !== undefined || in_.byDayRaw !== undefined) {
      return { kind: 'advanced', raw: in_.raw, reason: 'YEARLY without BYMONTH' }
    }
    return null
  }
  const month = parseIntStrict(in_.byMonthRaw)
  if (month === null || month < 1 || month > 12) {
    return { kind: 'advanced', raw: in_.raw, reason: 'BYMONTH out of range' }
  }
  common.byMonth = month
  if (in_.byMonthDayRaw !== undefined) {
    // The Yearly form has no last-day affordance (only Monthly does),
    // so a single BYMONTHDAY=-1 must round-trip through Advanced.
    // Without this, loading FREQ=YEARLY;BYMONTH=3;BYMONTHDAY=-1 into
    // the editor and saving would silently rewrite the rule to
    // BYMONTHDAY=1. Parse the value here (instead of comparing the
    // raw string) so equivalent forms like "-01" or " -1 " are
    // classified the same way.
    const tokens = in_.byMonthDayRaw.split(',')
    if (tokens.length === 1) {
      const parsed = parseIntStrict(tokens[0] ?? '')
      if (parsed === -1) {
        return {
          kind: 'advanced',
          raw: in_.raw,
          reason: 'YEARLY BYMONTHDAY=-1 outside Common-mode range',
        }
      }
    }
    return applyByMonthDay(common, in_.byMonthDayRaw, in_.raw)
  }
  if (in_.byDayRaw !== undefined) {
    return applyNthWeekday(common, in_.byDayRaw, in_.raw, 'YEARLY BYDAY without ordinal')
  }
  return null
}

// applyByMonthDay validates the value, mutates `common`, and returns
// null when the rule fits Common form. Per RFC 5545 §3.3.10 BYMONTHDAY
// is a comma-separated list of integers in 1..31 or -31..-1; everything
// else (non-integer, 0, |day|>31, empty token) is malformed and
// rrule-go rejects it. Single-value rules where day∈{-1} ∪ [1..31] map
// to Common; in-range values the form can't model (-2..-31) and any
// multi-value list classify as Advanced.
function applyByMonthDay(
  common: CommonRule,
  byMonthDayRaw: string,
  raw: string,
): ParseResult | null {
  const tokens = byMonthDayRaw.split(',')
  const days: number[] = []
  for (const token of tokens) {
    if (token === '') return invalid(raw, 'BYMONTHDAY empty token')
    const day = parseIntStrict(token)
    if (day === null) return invalid(raw, `malformed BYMONTHDAY ${token}`)
    if (day === 0) return invalid(raw, 'BYMONTHDAY=0 is not valid')
    if (day < -31 || day > 31) return invalid(raw, `BYMONTHDAY ${day} out of range`)
    days.push(day)
  }
  if (days.length !== 1) {
    return { kind: 'advanced', raw, reason: 'BYMONTHDAY list' }
  }
  const day = days[0]!
  if (day < 0 && day !== -1) {
    return { kind: 'advanced', raw, reason: 'BYMONTHDAY outside Common-mode range' }
  }
  common.dayInMonth = { kind: 'dayOfMonth', day }
  return null
}

function applyNthWeekday(
  common: CommonRule,
  byDayRaw: string,
  raw: string,
  reason: string,
): ParseResult | null {
  const ord = parseByDayOrdinal(byDayRaw)
  if (ord === null) return { kind: 'advanced', raw, reason }
  common.dayInMonth = { kind: 'nthWeekday', ordinal: ord.ordinal, weekday: ord.weekday }
  return null
}

// applyEndCondition mutates `common.end` from COUNT/UNTIL. Returns a
// terminal ParseResult only when the input isn't representable in
// Common form (both present, or UNTIL with time-of-day); otherwise null.
function applyEndCondition(
  common: CommonRule,
  count: number | undefined,
  untilRaw: string | undefined,
  raw: string,
): ParseResult | null {
  if (count !== undefined && untilRaw !== undefined) {
    return { kind: 'advanced', raw, reason: 'RRULE has both COUNT and UNTIL' }
  }
  if (count !== undefined) {
    common.end = { kind: 'count', count }
    return null
  }
  if (untilRaw !== undefined) {
    if (untilRaw.length === 8) {
      common.end = {
        kind: 'until',
        date: `${untilRaw.slice(0, 4)}-${untilRaw.slice(4, 6)}-${untilRaw.slice(6, 8)}`,
      }
      return null
    }
    // UNTIL with time-of-day is valid but not Common (spec §2.4).
    return { kind: 'advanced', raw, reason: 'UNTIL includes time-of-day' }
  }
  return null
}

// --- Server parity ---------------------------------------------------
//
// parseLikeServer mirrors how the daemon validates a rule: rrule-go
// v1.8.2's StrToROption followed by the bounds check in NewRRule. The
// shared fixture internal/recurrence/testdata/rrule_acceptance.json is
// run through both this function (rrule.test.ts) and the daemon
// (internal/recurrence/acceptance_test.go) to keep the two in step.

type ServerParse =
  | {
      ok: true
      // The last value of each property, as rrule-go keeps it.
      parts: Map<string, string>
      // Why the text is not the plain `KEY=VALUE;...` shape the form
      // writes (so it must stay raw), or null when it is.
      reshaped: string | null
    }
  | { ok: false; error: string }

const INT64_MIN = -(2n ** 63n)
const INT64_MAX = 2n ** 63n - 1n

// [min, max, alsoNegative] per rrule-go's validateBounds.
const INT_LIST_BOUNDS: Record<string, readonly [number, number, boolean] | null> = {
  BYSECOND: [0, 59, false],
  BYMINUTE: [0, 59, false],
  BYHOUR: [0, 23, false],
  BYMONTHDAY: [1, 31, true],
  BYYEARDAY: [1, 366, true],
  BYWEEKNO: [1, 53, true],
  BYMONTH: [1, 12, false],
  BYSETPOS: [1, 366, true],
  BYEASTER: null,
}

function parseLikeServer(input: string): ServerParse {
  const trimmed = goTrimSpace(input)
  const lines = trimmed.split('\n')
  if (lines.length > 2) return { ok: false, error: 'more than one RRULE line' }
  let reshaped: string | null = trimmed === input ? null : 'surrounding whitespace'
  if (lines.length === 2) {
    const dtstartError = checkDtstartLine(lines[0]!)
    if (dtstartError !== null) return { ok: false, error: dtstartError }
    reshaped = 'includes a DTSTART line'
  }
  let rule = lines[lines.length - 1]!
  if (rule.startsWith('RRULE:')) {
    rule = rule.slice('RRULE:'.length)
    reshaped ??= 'RRULE: prefix'
  }

  const parts = new Map<string, string>()
  for (const segment of rule.split(';')) {
    const keyValue = segment.split('=')
    if (keyValue.length !== 2) return { ok: false, error: `malformed segment "${segment}"` }
    const [key, value] = keyValue as [string, string]
    if (value === '') return { ok: false, error: `${key} has no value` }
    const error = checkValueFormat(key, value)
    if (error !== null) return { ok: false, error }
    if (parts.has(key)) reshaped ??= `repeats ${key}`
    parts.set(key, value)
  }
  if (!parts.has('FREQ')) return { ok: false, error: 'missing FREQ' }

  // rrule-go checks bounds only on the values it kept: the last of
  // each repeated property.
  for (const [key, value] of parts) {
    const error = checkValueBounds(key, value)
    if (error !== null) return { ok: false, error }
  }
  return { ok: true, parts, reshaped }
}

function checkValueFormat(key: string, value: string): string | null {
  switch (key) {
    case 'FREQ':
      return ALL_FREQS.has(value) ? null : `unknown FREQ value ${value}`
    case 'INTERVAL':
    case 'COUNT':
      return goAtoi(value) === null ? `${key} must be an integer` : null
    case 'UNTIL':
    case 'DTSTART':
      return isGoRRuleTime(value) ? null : `malformed ${key} ${value}`
    case 'WKST':
      return goWeekday(value) === null ? `malformed WKST ${value}` : null
    case 'BYDAY':
      return value.split(',').every((t) => goWeekday(t) !== null)
        ? null
        : `malformed BYDAY ${value}`
  }
  if (Object.hasOwn(INT_LIST_BOUNDS, key)) {
    return value.split(',').every((t) => goAtoi(t) !== null) ? null : `malformed ${key} ${value}`
  }
  return `unknown property ${key}`
}

function checkValueBounds(key: string, value: string): string | null {
  if (key === 'INTERVAL') {
    return goAtoi(value)! < 0n ? 'INTERVAL must not be negative' : null
  }
  if (key === 'BYDAY') {
    for (const token of value.split(',')) {
      const n = goWeekday(token)!.n
      if (n > 53n || n < -53n) return `BYDAY ordinal ${token} outside -53..53`
    }
    return null
  }
  const bounds = Object.hasOwn(INT_LIST_BOUNDS, key) ? INT_LIST_BOUNDS[key] : null
  if (!bounds) return null
  const [min, max, alsoNegative] = bounds
  for (const token of value.split(',')) {
    const n = goAtoi(token)!
    const inRange = n >= BigInt(min) && n <= BigInt(max)
    const inNegativeRange = alsoNegative && n <= BigInt(-min) && n >= BigInt(-max)
    if (!inRange && !inNegativeRange) return `${key} ${token} out of range`
  }
  return null
}

// goAtoi mirrors Go's strconv.Atoi on a 64-bit int: an optional sign
// and ASCII digits, within int64 range.
function goAtoi(s: string): bigint | null {
  if (!/^[+-]?[0-9]+$/.test(s)) return null
  const n = BigInt(s)
  return n < INT64_MIN || n > INT64_MAX ? null : n
}

// goWeekday mirrors rrule-go's strToWeekday: a two-letter weekday code,
// optionally preceded by any integer strconv.Atoi accepts.
function goWeekday(s: string): { n: bigint; weekday: Weekday } | null {
  if (s.length < 2) return null
  const weekday = s.slice(-2)
  if (!(WEEKDAYS as readonly string[]).includes(weekday)) return null
  if (s.length === 2) return { n: 0n, weekday: weekday as Weekday }
  const n = goAtoi(s.slice(0, -2))
  return n === null ? null : { n, weekday: weekday as Weekday }
}

// formNumber returns the value as a number when the Common form can
// hold it exactly: a positive safe integer. Called only on values
// goAtoi accepted.
function formNumber(s: string): number | null {
  const n = goAtoi(s)!
  return n >= 1n && n <= BigInt(Number.MAX_SAFE_INTEGER) ? Number(n) : null
}

// goTrimSpace mirrors strings.TrimSpace (Unicode White_Space).
function goTrimSpace(s: string): string {
  return s.replace(/^\p{White_Space}+|\p{White_Space}+$/gu, '')
}

// isGoRRuleTime mirrors rrule-go's strToTimeInLoc: YYYYMMDD,
// YYYYMMDDTHHMMSS, or (any other length) YYYYMMDDTHHMMSS[.fraction]Z,
// with real calendar dates and clock times.
function isGoRRuleTime(s: string): boolean {
  const pattern =
    s.length === 8
      ? /^(\d{4})(\d{2})(\d{2})$/
      : s.length === 15
        ? /^(\d{4})(\d{2})(\d{2})T(\d{2})(\d{2})(\d{2})$/
        : /^(\d{4})(\d{2})(\d{2})T(\d{2})(\d{2})(\d{2})(?:[.,]\d+)?Z$/
  const m = pattern.exec(s)
  if (!m) return false
  const [year = 0, month = 0, day = 0, hour = 0, minute = 0, second = 0] = m.slice(1).map(Number)
  return isRealDate(year, month, day) && hour <= 23 && minute <= 59 && second <= 59
}

function isRealDate(year: number, month: number, day: number): boolean {
  if (month < 1 || month > 12 || day < 1) return false
  const leap = year % 4 === 0 && (year % 100 !== 0 || year % 400 === 0)
  const daysInMonth = [31, leap ? 29 : 28, 31, 30, 31, 30, 31, 31, 30, 31, 30, 31][month - 1]!
  return day <= daysInMonth
}

// checkDtstartLine mirrors the DTSTART line rrule-go accepts before the
// RRULE line: DTSTART[;TZID=zone]:time.
function checkDtstartLine(line: string): string | null {
  const upper = goTrimSpace(line).toUpperCase()
  const nameLength = upper.search(/[;:]/)
  if (nameLength <= 0 || upper.slice(0, nameLength) !== 'DTSTART') {
    return 'first line must be DTSTART'
  }
  const fields = line.slice(nameLength + 1).split(':')
  if (fields.length > 2) return 'malformed DTSTART line'
  if (fields.length === 2) {
    const tzid = fields[0]!
    if (!tzid.startsWith('TZID=') || !isKnownTimeZone(tzid.slice('TZID='.length))) {
      return `unknown DTSTART ${tzid}`
    }
  }
  return isGoRRuleTime(fields[fields.length - 1]!) ? null : 'malformed DTSTART time'
}

// isKnownTimeZone approximates Go's time.LoadLocation with the
// browser's time-zone database.
function isKnownTimeZone(name: string): boolean {
  if (name === '') return false
  if (name === 'UTC' || name === 'Local') return true
  if (name.includes('..') || name.startsWith('/') || name.startsWith('\\')) return false
  try {
    new Intl.DateTimeFormat('en-US', { timeZone: name })
    return true
  } catch {
    return false
  }
}

function invalid(input: string, error: string): ParseResult {
  return { kind: 'invalid', raw: input, error }
}

// parseIntStrict reads one already-validated BYMONTHDAY or BYMONTH value.
function parseIntStrict(s: string): number | null {
  if (!/^[+-]?\d+$/.test(s)) return null
  return parseInt(s, 10)
}

// parseByDayPlain returns the list when BYDAY contains only un-prefixed
// weekday tokens; returns null if any token has an ordinal prefix.
function parseByDayPlain(s: string): Weekday[] | null {
  const out: Weekday[] = []
  for (const t of s.split(',')) {
    const m = /^([A-Z]{2})$/.exec(t)
    if (!m) return null
    if (!(WEEKDAYS as readonly string[]).includes(m[1]!)) return null
    out.push(m[1] as Weekday)
  }
  return out
}

// parseByDayOrdinal returns the single (ordinal, weekday) pair when
// BYDAY is exactly one ordinal-prefixed token. Returns null otherwise
// (no prefix, multiple tokens, etc).
function parseByDayOrdinal(s: string): { ordinal: Ordinal; weekday: Weekday } | null {
  if (s.includes(',')) return null
  const m = /^([+-]?\d+)([A-Z]{2})$/.exec(s)
  if (!m) return null
  const ordinal = parseInt(m[1]!, 10)
  if (ordinal === 0 || ordinal < -1 || ordinal > 5) {
    // Spec §2.3: ordinal ∈ {-1, 1..5}. Other ordinals (e.g. -2MO) are
    // valid RFC but outside Common-mode controls.
    return null
  }
  if (!(WEEKDAYS as readonly string[]).includes(m[2]!)) return null
  // The range check above is the runtime source of truth; `parseInt`
  // returns `number`, so we cast to the literal union here.
  return { ordinal: ordinal as Ordinal, weekday: m[2] as Weekday }
}

function sortWeekdays(days: Weekday[]): Weekday[] {
  const order = new Map(WEEKDAYS.map((w, i) => [w, i]))
  // `?? 0` is dead-defensive — every Weekday is keyed in `order`.
  return [...days].sort((a, b) => (order.get(a) ?? 0) - (order.get(b) ?? 0))
}

// serializeRRule emits the canonical Common-mode form described in
// spec §2.5. Parts order: FREQ;INTERVAL[;BYMONTH][;BYMONTHDAY|BYDAY]
// [;UNTIL|COUNT]. INTERVAL is always emitted (even =1) so diff logic
// can compare strings without re-parsing. Weekdays are sorted.
export function serializeRRule(rule: CommonRule): string {
  const parts: string[] = [`FREQ=${rule.freq}`, `INTERVAL=${rule.interval}`]

  if (rule.byMonth !== undefined) {
    parts.push(`BYMONTH=${rule.byMonth}`)
  }

  if (rule.dayInMonth !== undefined) {
    if (rule.dayInMonth.kind === 'dayOfMonth') {
      parts.push(`BYMONTHDAY=${rule.dayInMonth.day}`)
    } else {
      parts.push(`BYDAY=${rule.dayInMonth.ordinal}${rule.dayInMonth.weekday}`)
    }
  } else if (rule.byDay && rule.byDay.length > 0) {
    parts.push(`BYDAY=${sortWeekdays(rule.byDay).join(',')}`)
  }

  if (rule.end) {
    if (rule.end.kind === 'count') {
      parts.push(`COUNT=${rule.end.count}`)
    } else if (rule.end.kind === 'until') {
      parts.push(`UNTIL=${rule.end.date.split('-').join('')}`)
    }
    // "never" emits nothing.
  }

  return parts.join(';')
}

export const WEEKDAY_LABEL: Record<Weekday, string> = {
  MO: 'Mon',
  TU: 'Tue',
  WE: 'Wed',
  TH: 'Thu',
  FR: 'Fri',
  SA: 'Sat',
  SU: 'Sun',
}

export const WEEKDAY_LONG: Record<Weekday, string> = {
  MO: 'Monday',
  TU: 'Tuesday',
  WE: 'Wednesday',
  TH: 'Thursday',
  FR: 'Friday',
  SA: 'Saturday',
  SU: 'Sunday',
}

export const MONTH_LONG = [
  'January',
  'February',
  'March',
  'April',
  'May',
  'June',
  'July',
  'August',
  'September',
  'October',
  'November',
  'December',
]

const ORDINAL = ['', '1st', '2nd', '3rd', '4th', '5th']

// formatOrdinal turns the typed Ordinal into its display string. The
// CommonRule.dayInMonth type excludes 0, so ORDINAL[ordinal] is always
// a non-empty string for ordinal >= 1; -1 renders as "last".
function formatOrdinal(ordinal: Ordinal): string {
  return ordinal === -1 ? 'last' : ORDINAL[ordinal]!
}

// formatRRule produces the one-line summary used in the project header list and task views.
export function formatRRule(input: string): string {
  const parsed = parseRRule(input)
  if (parsed.kind === 'invalid') return 'Invalid recurrence'
  if (parsed.kind === 'advanced') {
    const raw = parsed.raw
    if (raw.length <= 40) return `Advanced: ${raw}`
    return `Advanced: ${raw.slice(0, 40)}…`
  }
  return formatCommon(parsed.rrule)
}

function formatCommon(r: CommonRule): string {
  const head = formatHead(r)
  const tail = formatTail(r)
  return tail ? `${head}${tail}` : head
}

function formatHead(r: CommonRule): string {
  switch (r.freq) {
    case 'DAILY':
      return r.interval === 1 ? 'Daily' : `Every ${r.interval} days`
    case 'WEEKLY': {
      const cadence = r.interval === 1 ? 'Weekly' : `Every ${r.interval} weeks`
      if (r.byDay && r.byDay.length > 0) {
        const names = r.byDay.map((d) => WEEKDAY_LABEL[d]).join(', ')
        return `${cadence} on ${names}`
      }
      return cadence
    }
    case 'MONTHLY': {
      const cadence = r.interval === 1 ? 'Monthly' : `Every ${r.interval} months`
      if (r.dayInMonth?.kind === 'dayOfMonth') {
        return r.dayInMonth.day === -1
          ? `${cadence} on the last day`
          : `${cadence} on day ${r.dayInMonth.day}`
      }
      if (r.dayInMonth?.kind === 'nthWeekday') {
        return `${cadence} on the ${formatOrdinal(r.dayInMonth.ordinal)} ${WEEKDAY_LONG[r.dayInMonth.weekday]}`
      }
      return cadence
    }
    case 'YEARLY': {
      const cadence = r.interval === 1 ? 'Yearly' : `Every ${r.interval} years`
      if (r.byMonth === undefined) return cadence
      // Parser validates 1..12 (classifyYearly); byMonth stays `number`
      // for ergonomics in editor form code, so the `!` is the type-side
      // counterpart to that runtime invariant.
      const month = MONTH_LONG[r.byMonth - 1]!
      if (r.dayInMonth?.kind === 'dayOfMonth') {
        return r.dayInMonth.day === -1
          ? `${cadence} on the last day of ${month}`
          : `${cadence} on ${month} ${r.dayInMonth.day}`
      }
      if (r.dayInMonth?.kind === 'nthWeekday') {
        return `${cadence} on the ${formatOrdinal(r.dayInMonth.ordinal)} ${WEEKDAY_LONG[r.dayInMonth.weekday]} of ${month}`
      }
      return `${cadence} in ${month}`
    }
  }
}

function formatTail(r: CommonRule): string {
  if (!r.end || r.end.kind === 'never') return ''
  if (r.end.kind === 'count') {
    const noun = r.end.count === 1 ? 'time' : 'times'
    return `, ${r.end.count} ${noun}`
  }
  return ` until ${r.end.date}`
}
