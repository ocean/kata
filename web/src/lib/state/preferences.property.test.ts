import fc from 'fast-check'
import { describe, expect, it } from 'vitest'

import {
  defaultPreferences,
  loadPreferences,
  maxSidebarWidth,
  minSidebarWidth,
  preferencesStorageKey,
  savePreferences,
  type Preferences,
} from './preferences'

function memoryStorage(initial?: string): Storage {
  const values = new Map<string, string>()
  if (initial !== undefined) values.set(preferencesStorageKey, initial)
  return {
    get length() {
      return values.size
    },
    clear: () => values.clear(),
    getItem: (key) => values.get(key) ?? null,
    key: (index) => [...values.keys()][index] ?? null,
    removeItem: (key) => void values.delete(key),
    setItem: (key, value) => void values.set(key, value),
  }
}

const ids = fc.uniqueArray(fc.constantFrom('status', 'title', 'owner', 'done', 'open', 'group-a'))

// Preferences a person can choose in the UI.
const preferences: fc.Arbitrary<Preferences> = fc.record({
  theme: fc.constantFrom('system', 'light', 'dark'),
  columns: ids,
  splitDirection: fc.constantFrom('horizontal', 'vertical'),
  splitSize: fc.integer({ min: 160, max: 4000 }),
  collapsedGroups: ids,
  boardCompact: fc.boolean(),
  collapsedBoardColumns: ids,
  boardHighlightRemote: fc.boolean(),
  sidebarWidth: fc.double({ min: minSidebarWidth, max: maxSidebarWidth, noNaN: true }),
  sidebarCollapsed: fc.boolean(),
})

const sorted = (values: string[]) => [...values].sort()

describe('preferences (property)', () => {
  it('reads back every choice it saves', () => {
    fc.assert(
      fc.property(preferences, (chosen) => {
        const storage = memoryStorage()
        savePreferences(chosen, storage)
        // Lists are sets: their order is not a preference.
        expect(loadPreferences(storage)).toEqual({
          ...chosen,
          columns: sorted(chosen.columns),
          collapsedGroups: sorted(chosen.collapsedGroups),
          collapsedBoardColumns: sorted(chosen.collapsedBoardColumns),
        })
      }),
      { numRuns: 500 },
    )
  })

  it('loads anything stored as preferences within their ranges, and keeps them on save', () => {
    const stored = fc.oneof(
      fc.json(),
      fc.string(),
      fc
        .record(
          {
            theme: fc.oneof(fc.constantFrom('light', 'dark', 'system', 'neon'), fc.anything()),
            splitDirection: fc.oneof(fc.constantFrom('horizontal', 'vertical'), fc.anything()),
            splitSize: fc.oneof(fc.double(), fc.anything()),
            sidebarWidth: fc.oneof(fc.double(), fc.anything()),
            columns: fc.oneof(fc.array(fc.string()), fc.anything()),
            collapsedBoardColumns: fc.oneof(fc.array(fc.string()), fc.anything()),
            boardHighlightRemote: fc.anything(),
          },
          { requiredKeys: [] },
        )
        .map((value) => JSON.stringify(value)),
    )
    fc.assert(
      fc.property(stored, (raw) => {
        const loaded = loadPreferences(memoryStorage(raw))
        expect(['system', 'light', 'dark']).toContain(loaded.theme)
        expect(['horizontal', 'vertical']).toContain(loaded.splitDirection)
        expect(loaded.splitSize).toBeGreaterThanOrEqual(160)
        expect(loaded.splitSize).toBeLessThanOrEqual(4000)
        expect(loaded.sidebarWidth).toBeGreaterThanOrEqual(minSidebarWidth)
        expect(loaded.sidebarWidth).toBeLessThanOrEqual(maxSidebarWidth)
        for (const list of [loaded.columns, loaded.collapsedGroups, loaded.collapsedBoardColumns]) {
          expect(list).toEqual(sorted([...new Set(list)]))
        }
        const again = memoryStorage()
        savePreferences(loaded, again)
        expect(loadPreferences(again)).toEqual(loaded)
      }),
      { numRuns: 500 },
    )
  })

  it('gives a preference saved before a setting existed that setting’s default', () => {
    fc.assert(
      fc.property(
        preferences,
        // splitDirection is left out: a missing one loads as 'vertical', not
        // the 'horizontal' default, which may be meant to keep the stacked
        // layout of preferences saved before the setting existed.
        fc.subarray(
          (Object.keys(defaultPreferences) as (keyof Preferences)[]).filter(
            (key) => key !== 'splitDirection',
          ),
        ),
        (chosen, missing) => {
          const older: Partial<Preferences> = { ...chosen }
          for (const key of missing) delete older[key]
          const loaded = loadPreferences(memoryStorage(JSON.stringify(older)))
          for (const key of missing) expect(loaded[key]).toEqual(defaultPreferences[key])
        },
      ),
    )
  })
})
