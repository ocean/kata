import fc from 'fast-check'
import { describe, expect, it } from 'vitest'

import { applicationBaseURL, applicationRoutePath, applicationURL } from './applicationBase'

const origin = 'https://daemon.example'

const segment = fc.constantFrom('tools', 'tasks', 'api', 'kata', 'a', 'assets', 'v1')
const mount = fc.array(segment, { maxLength: 3 }).map((parts) => parts.join('/'))

// A browser application served from the root or below a path prefix. The
// daemon's own API lives at /api, so the application is never mounted there.
const base = mount
  .filter((prefix) => prefix !== 'api' && !prefix.startsWith('api/'))
  .map((prefix) =>
    applicationBaseURL(
      new URL(`${origin}/${prefix ? `${prefix}/` : ''}assets/app-a1b2c3.js`),
      origin,
    ),
  )

const path = fc
  .tuple(fc.constantFrom('', '/api', '/api/v1', '/kata', '/apix', '/assets'), mount)
  .map(([head, tail]) => `${head}${tail ? `/${tail}` : ''}` || '/')

const target = fc.oneof(
  path,
  fc.tuple(path, fc.constantFrom('?view=today', '?q=%2Fapi', '#top')).map(([p, rest]) => p + rest),
  path.map((p) => `https://other.example${p}`),
)

describe('application base (property)', () => {
  it('finds the mount path in front of the last /assets/ of the entry script', () => {
    fc.assert(
      fc.property(mount, (prefix) => {
        const found = applicationBaseURL(
          new URL(`${origin}/${prefix ? `${prefix}/` : ''}assets/app-a1b2c3.js`),
          origin,
        )
        expect(found.href).toBe(`${origin}/${prefix ? `${prefix}/` : ''}`)
        expect(applicationRoutePath(found)).toBe(prefix ? `/${prefix}/` : '/kata')
      }),
    )
  })

  it('sends API requests below the mount, once, and leaves everything else alone', () => {
    fc.assert(
      fc.property(base, target, (mounted, input) => {
        const before = new URL(input, origin)
        const after = applicationURL(input, mounted)
        // Moving an already moved URL changes nothing.
        expect(applicationURL(after, mounted).href).toBe(after.href)
        expect(after.search).toBe(before.search)
        expect(after.hash).toBe(before.hash)
        const api = before.pathname === '/api' || before.pathname.startsWith('/api/')
        if (api && before.origin === mounted.origin) {
          // Every API request of this daemon goes below the mount, keeping its path.
          expect(after.pathname.startsWith(mounted.pathname)).toBe(true)
          expect(after.pathname.endsWith(before.pathname)).toBe(true)
        } else {
          // Pages, assets, and other origins are not moved.
          expect(after.href).toBe(before.href)
        }
      }),
      { numRuns: 1000 },
    )
  })
})
