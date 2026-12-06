package pgstore

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"hegel.dev/go/hegel"
)

// instantKeySQL must order stored timestamps by instant in every layout
// parseStoredTime accepts: ordinary writes' millisecond layout and, because
// federation sync stores a peer's text as sent, RFC3339 with any number of
// fractional digits and any offset, and the space-separated layouts with or
// without a numeric offset (UTC without one).
func TestInstantKeySQLOrdersStoredLayoutsByInstantProperty(t *testing.T) {
	ctx := t.Context()
	store := openUIStore(t)
	base := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	layouts := []string{
		storedTimeFormat, // ordinary writes: always three fractional digits
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
	}

	hegel.Test(t, func(ht *hegel.T) {
		count := hegel.Draw(ht, hegel.Integers(2, 8))
		instants := make([]time.Time, count)
		stored := make([]string, count)
		for i := range count {
			at := base.Add(time.Duration(hegel.Draw(ht, hegel.Integers[int64](0, 3_000_000_000))))
			if hegel.Draw(ht, hegel.Booleans()) {
				at = at.Truncate(time.Second / time.Duration(hegel.Draw(ht, hegel.SampledFrom([]int64{1, 10, 1000}))))
			}
			layout := hegel.Draw(ht, hegel.SampledFrom(layouts))
			zone := time.UTC
			if strings.HasSuffix(layout, "07:00") {
				zone = time.FixedZone("", hegel.Draw(ht, hegel.Integers(-12*60, 14*60))*60)
			}
			switch layout {
			case time.RFC3339, "2006-01-02 15:04:05":
				at = at.Truncate(time.Second) // these layouts drop the fraction
			case storedTimeFormat:
				at = at.Truncate(time.Millisecond)
			}
			stored[i] = at.In(zone).Format(layout)
			parsed, err := parseStoredTime(stored[i])
			if err != nil || !parsed.Equal(at) {
				ht.Fatalf("generator wrote %q, which parses as %v, %v; want %v", stored[i], parsed, err, at)
			}
			instants[i] = at
		}

		values := make([]string, count)
		args := make([]any, count)
		for i, value := range stored {
			values[i] = fmt.Sprintf("(%d, $%d::text)", i, i+1)
			args[i] = value
		}
		rows, err := store.QueryContext(ctx, // #nosec G202 -- only generated placeholders and package SQL are interpolated.
			`SELECT s.id, `+instantKeySQL("s", "at")+` FROM (VALUES `+strings.Join(values, ", ")+`) AS s(id, at)`, args...)
		if err != nil {
			ht.Fatal(err)
		}
		keys := make([]string, count)
		for rows.Next() {
			var id int
			var key string
			if err := rows.Scan(&id, &key); err != nil {
				ht.Fatal(err)
			}
			keys[id] = key
		}
		if err := rows.Close(); err != nil {
			ht.Fatal(err)
		}

		for i := range count {
			for j := range count {
				want := instants[i].Compare(instants[j])
				got := strings.Compare(keys[i], keys[j])
				if want != got {
					ht.Fatalf("%q vs %q: instants compare %d, keys compare %d\nkeys %q vs %q",
						stored[i], stored[j], want, got, keys[i], keys[j])
				}
			}
		}
	}, hegel.WithTestCases(500), hegel.WithDatabase(t.TempDir()))
}
