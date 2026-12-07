import fc from 'fast-check'
import { describe, expect, it } from 'vitest'

import { parseRoute, serializeRoute, systemViews, validUID, type KataRoute } from './router'

const origin = 'https://daemon.example'
const crockford = '0123456789ABCDEFGHJKMNPQRSTVWXYZ'.split('')

const uid = fc
  .tuple(
    fc.constantFrom(...'01234567'.split('')),
    fc.string({ unit: fc.constantFrom(...crockford), minLength: 25, maxLength: 25 }),
  )
  .map(([first, rest]) => first + rest)

// Text a person could put in a link: spaces, '#', '&', '=', '+', '%' and
// non-ASCII, which all need escaping in a query string.
const text = fc.oneof(
  fc.string({ unit: 'grapheme', maxLength: 12 }),
  fc.string({ unit: fc.constantFrom(' ', '#', '&', '=', '+', '%', 'a', 'é', '/'), maxLength: 6 }),
  fc.constantFrom('example', 'spoke-project', 'abc4', 'spoke-project#abc4'),
)

const routePath = fc.constantFrom('/kata', '/tools/tasks/', '/tools/tasks')

const anyValue = fc.oneof(
  text,
  uid,
  uid.map((value) => `${value}#abc4`),
  fc.constantFrom(...systemViews, 'settings', 'credentials', 'access', 'board', '1'),
)

// A query string built from the parameters the router reads, in any order,
// with any values, plus repeated and unknown keys. Each key mostly gets the
// values the app writes for it, so combinations like a board with a graph
// flag on an issue come up often.
const rawQuery = fc.array(
  fc.oneof(
    fc.tuple(
      fc.constant('view'),
      fc.oneof(fc.constantFrom(...systemViews, 'settings', 'credentials'), anyValue),
    ),
    fc.tuple(
      fc.constant('section'),
      fc.oneof(fc.constantFrom('appearance', 'backups', 'search', 'access'), anyValue),
    ),
    fc.tuple(fc.constantFrom('scope', 'issue'), fc.oneof(uid, anyValue)),
    fc.tuple(fc.constant('graph'), fc.oneof(fc.constant('1'), anyValue)),
    fc.tuple(fc.constant('layout'), fc.oneof(fc.constant('board'), anyValue)),
    fc.tuple(
      fc.constantFrom('label', 'owner', 'relationship', 'status', 'text', 'other'),
      anyValue,
    ),
  ),
  { maxLength: 8 },
)

// A trimmed, non-empty, unique, sorted list: the only form parseRoute returns.
const filterValues = fc
  .array(text, { maxLength: 4 })
  .map((values) => [...new Set(values.map((value) => value.trim()).filter(Boolean))].sort())

const filters = fc.record(
  {
    status: filterValues,
    owner: filterValues,
    label: filterValues,
    relationship: filterValues,
    text: text.map((value) => value.trim()).filter(Boolean),
  },
  { requiredKeys: ['status', 'owner', 'label', 'relationship'] },
)

// A link the router keeps verbatim: a short or qualified reference that is not
// a pair of full UIDs.
const link = fc
  .record({ scope: fc.option(text.filter(Boolean), { nil: undefined }), issue: text })
  .filter(
    ({ scope, issue }) =>
      issue !== '' &&
      ((scope !== undefined && !validUID(scope)) || !validUID(issue)) &&
      (scope !== undefined || issue.includes('#')),
  )
  .map(({ scope, issue }) => (scope === undefined ? { issue } : { scope, issue }))

const kataRoute: fc.Arbitrary<KataRoute> = fc.oneof(
  fc
    .record({
      view: fc.option(fc.constantFrom(...systemViews), { nil: undefined }),
      target: fc.oneof(
        fc.record({ projectUID: fc.option(uid, { nil: undefined }), issueUID: uid }),
        fc.record({ projectUID: fc.option(uid, { nil: undefined }) }),
        fc.record({ link }),
      ),
      graph: fc.boolean(),
      board: fc.boolean(),
      filters,
    })
    .map(({ view, target, graph, board, filters }) => {
      const hasIssue = 'link' in target || 'issueUID' in target
      const route: KataRoute = { kind: 'kata', graph: graph && hasIssue && !board, filters }
      if (view) route.view = view
      if ('link' in target) route.link = target.link
      else {
        if (target.projectUID) route.projectUID = target.projectUID
        if ('issueUID' in target) route.issueUID = target.issueUID
      }
      if (board) route.board = true
      return route
    }),
  fc
    .option(
      fc.constantFrom<'appearance' | 'backups' | 'search' | 'access'>(
        'appearance',
        'backups',
        'search',
        'access',
      ),
      { nil: undefined },
    )
    .map(
      (section): KataRoute => ({
        kind: 'kata',
        view: 'settings',
        ...(section ? { section } : {}),
        graph: false,
        filters: { status: [], owner: [], label: [], relationship: [] },
      }),
    ),
)

function parse(href: string, path: string): KataRoute {
  return parseRoute(new URL(href, origin), path)
}

describe('route links (property)', () => {
  it('reads back every route it writes', () => {
    fc.assert(
      fc.property(kataRoute, routePath, (route, path) => {
        expect(parse(serializeRoute(route, path), path)).toEqual(route)
      }),
      { numRuns: 500 },
    )
  })

  it('writes any address it reads as a link that reads back the same', () => {
    fc.assert(
      fc.property(rawQuery, routePath, (query, path) => {
        const params = new URLSearchParams()
        for (const [name, value] of query) params.append(name, value)
        const route = parse(`${path}?${params.toString()}`, path)
        fc.pre(route.kind === 'kata')
        const written = serializeRoute(route, path)
        expect(parse(written, path)).toEqual(route)
        // One route has one address, whatever order the query was in.
        expect(serializeRoute(parse(written, path), path)).toBe(written)
      }),
      { numRuns: 1000 },
    )
  })

  it('writes filters independently of the order they were chosen in', () => {
    fc.assert(
      fc.property(
        kataRoute,
        fc.array(fc.nat(), { minLength: 16, maxLength: 16 }),
        (route, keys) => {
          fc.pre(route.kind === 'kata')
          const shuffle = (values: string[]) =>
            values
              .map((value, index) => ({ value, key: keys[index % keys.length]! }))
              .sort((a, b) => a.key - b.key)
              .map(({ value }) => value)
          const reordered: KataRoute = {
            ...route,
            filters: {
              ...route.filters,
              status: shuffle(route.filters.status),
              owner: shuffle(route.filters.owner),
              label: shuffle([...route.filters.label, ...route.filters.label]),
              relationship: shuffle(route.filters.relationship),
            },
          }
          expect(serializeRoute(reordered)).toBe(serializeRoute(route))
        },
      ),
    )
  })
})
