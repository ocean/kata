import fc from 'fast-check'
import { describe, expect, it } from 'vitest'

import {
  KATA_OPTIONAL_TASK_COLUMNS,
  KATA_TASK_COLUMNS_STORAGE_KEY,
  KATA_TASK_COLUMN_WIDTHS_STORAGE_KEY,
  loadKataTaskColumnVisibility,
  loadKataTaskColumnWidths,
  persistKataTaskColumnVisibility,
  persistKataTaskColumnWidths,
  summarizeBlockedBy,
  type KataTaskColumnVisibility,
} from './columns'

function memoryStorage(entries: Record<string, string> = {}) {
  const values = new Map(Object.entries(entries))
  return {
    getItem: (key: string) => values.get(key) ?? null,
    setItem: (key: string, value: string) => void values.set(key, value),
  }
}

const columnIDs = KATA_OPTIONAL_TASK_COLUMNS.map((column) => column.id)

const visibility: fc.Arbitrary<KataTaskColumnVisibility> = fc
  .tuple(...columnIDs.map(() => fc.boolean()))
  .map(
    (shown) =>
      Object.fromEntries(
        columnIDs.map((id, index) => [id, shown[index]]),
      ) as KataTaskColumnVisibility,
  )

describe('list columns (property)', () => {
  it('reads back the columns a person chose to show', () => {
    fc.assert(
      fc.property(visibility, (chosen) => {
        const storage = memoryStorage()
        persistKataTaskColumnVisibility(chosen, storage)
        expect(loadKataTaskColumnVisibility(storage)).toEqual(chosen)
      }),
    )
  })

  it('reads back column widths as whole pixels between 48 and 480', () => {
    const widths = fc.dictionary(
      fc.constantFrom(...columnIDs, 'date', 'closed', 'title', '__proto__'),
      fc.oneof(fc.double(), fc.integer({ min: 48, max: 480 })),
    )
    fc.assert(
      fc.property(widths, (chosen) => {
        const storage = memoryStorage()
        persistKataTaskColumnWidths(chosen, storage)
        const loaded = loadKataTaskColumnWidths(storage) as Record<string, number>
        for (const [column, width] of Object.entries(loaded)) {
          expect([...columnIDs, 'date', 'closed']).toContain(column)
          expect(Number.isInteger(width)).toBe(true)
          expect(width).toBeGreaterThanOrEqual(48)
          expect(width).toBeLessThanOrEqual(480)
        }
        for (const [column, width] of Object.entries(chosen)) {
          const known = ([...columnIDs, 'date', 'closed'] as string[]).includes(column)
          if (!known || !Number.isFinite(width)) {
            expect(Object.hasOwn(loaded, column)).toBe(false)
          } else if (Number.isInteger(width) && width >= 48 && width <= 480) {
            // A width the user could have dragged to comes back unchanged.
            expect(loaded[column]).toBe(width)
          }
        }
      }),
    )
  })

  it('never fails to load whatever is in storage', () => {
    fc.assert(
      fc.property(fc.oneof(fc.json(), fc.string()), fc.oneof(fc.json(), fc.string()), (a, b) => {
        const storage = memoryStorage({
          [KATA_TASK_COLUMNS_STORAGE_KEY]: a,
          [KATA_TASK_COLUMN_WIDTHS_STORAGE_KEY]: b,
        })
        const shown = loadKataTaskColumnVisibility(storage)
        expect(Object.keys(shown).sort()).toEqual([...columnIDs].sort())
        expect(typeof loadKataTaskColumnWidths(storage)).toBe('object')
      }),
    )
  })
})

describe('blocked-by summary (property)', () => {
  const project = fc.constantFrom('spoke-project', 'hub-project', 'hub', 'hub#project')
  const blocker = fc
    .tuple(project, fc.constantFrom('abc4', 'x9zz', 'q2r7'))
    .map(([name, short]) => ({
      uid: `${name}-${short}`,
      short_id: short,
      qualified_id: `${name}#${short}`,
    }))

  it('shows up to three blockers, counts the rest, and names every one on hover', () => {
    fc.assert(
      fc.property(fc.array(blocker, { maxLength: 7 }), project, (blockers, rowProject) => {
        const summary = summarizeBlockedBy(blockers, `${rowProject}#row1`)
        const shown = summary.ids === '' ? [] : summary.ids.split(', ')
        expect(shown).toHaveLength(Math.min(3, blockers.length))
        expect(summary.more).toBe(blockers.length > 3 ? `+${blockers.length - 3}` : '')
        expect(summary.title).toBe(blockers.map((item) => item.qualified_id).join(', '))
        shown.forEach((id, index) => {
          const item = blockers[index]!
          // The row's own project is implied; other projects stay qualified.
          expect(id).toBe(
            item.qualified_id === `${rowProject}#${item.short_id}`
              ? item.short_id
              : item.qualified_id,
          )
        })
      }),
    )
  })
})
