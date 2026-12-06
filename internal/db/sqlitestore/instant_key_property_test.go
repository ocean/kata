package sqlitestore

import (
	"fmt"
	"testing"
	"time"

	"hegel.dev/go/hegel"
)

// instantKeySQL must order stored timestamps by instant whatever layout a
// writer used: ordinary writes' millisecond RFC3339, RFC3339 with any number
// of fractional digits and any offset, and the Go time.Time text form that
// imports store, whose zone abbreviation may itself look like an offset.
func TestInstantKeySQLOrdersStoredLayoutsByInstantProperty(t *testing.T) {
	ctx := t.Context()
	store := openUIStore(t)
	_, err := store.ExecContext(ctx, `CREATE TEMP TABLE stamps (id INTEGER PRIMARY KEY, at TEXT NOT NULL)`)
	if err != nil {
		t.Fatal(err)
	}
	key := instantKeySQL("s", "at")
	base := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)

	hegel.Test(t, func(ht *hegel.T) {
		count := hegel.Draw(ht, hegel.Integers(2, 8))
		instants := make([]time.Time, count)
		stored := make([]string, count)
		for i := range count {
			// Instants within a few seconds of each other, so ties and
			// sub-second differences are common.
			at := base.Add(time.Duration(hegel.Draw(ht, hegel.Integers[int64](0, 3_000_000_000))))
			if hegel.Draw(ht, hegel.Booleans()) {
				at = at.Truncate(time.Second / time.Duration(hegel.Draw(ht, hegel.SampledFrom([]int64{1, 10, 1000}))))
			}
			offset := hegel.Draw(ht, hegel.Integers(-12*60, 14*60)) * 60
			// Real zones name themselves with letters, or with their own
			// offset in tz style (+04, -03, +0530), never another offset.
			name := hegel.Draw(ht, hegel.SampledFrom([]string{"UTC", "PDT", "CEST", "IST"}))
			if hegel.Draw(ht, hegel.Booleans()) {
				name = tzNumericName(offset)
			}
			zone := time.FixedZone(name, offset)
			switch hegel.Draw(ht, hegel.Integers(0, 3)) {
			case 0: // ordinary writes
				at = at.Truncate(time.Millisecond)
				stored[i] = at.UTC().Format(sqliteTimeFormat)
			case 1:
				stored[i] = at.UTC().Format(time.RFC3339Nano)
			case 2:
				stored[i] = at.In(zone).Format(time.RFC3339Nano)
			default: // imports
				stored[i] = at.In(zone).String()
			}
			instants[i] = at
		}

		if _, err := store.ExecContext(ctx, `DELETE FROM stamps`); err != nil {
			ht.Fatal(err)
		}
		for i, value := range stored {
			if _, err := store.ExecContext(ctx, `INSERT INTO stamps (id, at) VALUES (?, ?)`, i, value); err != nil {
				ht.Fatal(err)
			}
		}
		keys := make([]string, count)
		rows, err := store.QueryContext(ctx, `SELECT s.id, `+key+` FROM stamps s`)
		if err != nil {
			ht.Fatal(err)
		}
		for rows.Next() {
			var id int
			var k *string
			if err := rows.Scan(&id, &k); err != nil {
				ht.Fatal(err)
			}
			if k == nil {
				ht.Fatalf("no key for stored %q", stored[id])
			}
			keys[id] = *k
		}
		if err := rows.Close(); err != nil {
			ht.Fatal(err)
		}

		for i := range count {
			for j := range count {
				want := instants[i].Compare(instants[j])
				got := compareStrings(keys[i], keys[j])
				if want != got {
					ht.Fatalf("%q vs %q: instants compare %d, keys compare %d\nkeys %q vs %q",
						stored[i], stored[j], want, got, keys[i], keys[j])
				}
			}
		}
	}, hegel.WithTestCases(500), hegel.WithDatabase(t.TempDir()))
}

func compareStrings(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	default:
		return 0
	}
}

// tzNumericName names a zone by its offset the way the tz database does
// for zones without letters: +04, -03, +0530.
func tzNumericName(offset int) string {
	sign := '+'
	if offset < 0 {
		sign, offset = '-', -offset
	}
	hours, minutes := offset/3600, offset%3600/60
	if minutes == 0 {
		return fmt.Sprintf("%c%02d", sign, hours)
	}
	return fmt.Sprintf("%c%02d%02d", sign, hours, minutes)
}
