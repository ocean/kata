package db_test

import (
	"testing"
	"time"

	"go.kenn.io/kata/internal/db"
	"hegel.dev/go/hegel"
)

// hlcBaseMS keeps drawn clocks near a realistic epoch while leaving room for
// skew on both sides.
const hlcBaseMS = int64(1_780_000_000_000)

func drawHLC(tc hegel.TestCase) db.EventHLCTimestamp {
	return db.EventHLCTimestamp{
		PhysicalMS: hlcBaseMS + hegel.Draw(tc, hegel.Integers[int64](-5, 5)),
		Counter:    hegel.Draw(tc, hegel.Integers[int64](0, 4)),
	}
}

func drawWallClock(tc hegel.TestCase) time.Time {
	return time.UnixMilli(hlcBaseMS + hegel.Draw(tc, hegel.Integers[int64](-5, 5))).UTC()
}

// NextEventHLCValue stamps a local event after the replica's last stamp. The
// result must sort strictly after last, never fall behind the wall clock, and
// never run ahead of both: the physical part is exactly max(now, last).
func TestHLCNextIsAfterLastAndTracksWallClockProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		last := drawHLC(ht)
		now := drawWallClock(ht)

		got := db.NextEventHLCValue(last, now)

		if db.CompareEventHLC(got, last) <= 0 {
			ht.Fatalf("next %+v does not sort after last %+v", got, last)
		}
		if want := max(now.UnixMilli(), last.PhysicalMS); got.PhysicalMS != want {
			ht.Fatalf("next physical = %d, want max(now, last) = %d", got.PhysicalMS, want)
		}
	}, hegel.WithTestCases(300), hegel.WithDatabase(t.TempDir()))
}

// AdvanceEventHLC runs when a replica applies a foreign event. The result must
// sort strictly after both the local clock and the incoming stamp, so causally
// later local work orders after what it saw, and its physical part must be
// exactly max(now, local, incoming) so a skewed peer cannot push it further.
func TestHLCAdvanceDominatesLocalAndIncomingProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		local := drawHLC(ht)
		incoming := drawHLC(ht)
		now := drawWallClock(ht)

		got := db.AdvanceEventHLC(local, incoming, now)

		if db.CompareEventHLC(got, local) <= 0 {
			ht.Fatalf("advance %+v does not sort after local %+v", got, local)
		}
		if db.CompareEventHLC(got, incoming) <= 0 {
			ht.Fatalf("advance %+v does not sort after incoming %+v", got, incoming)
		}
		if want := max(now.UnixMilli(), local.PhysicalMS, incoming.PhysicalMS); got.PhysicalMS != want {
			ht.Fatalf("advance physical = %d, want %d", got.PhysicalMS, want)
		}
	}, hegel.WithTestCases(300), hegel.WithDatabase(t.TempDir()))
}

// Replicas with skewed, possibly stalled wall clocks stamp local events and
// exchange them. Every replica's stamps must strictly increase, and an event
// stamped after applying a foreign event must sort after that foreign event
// (happens-before is preserved by the merge order).
func TestHLCReplicasPreserveHappensBeforeProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		const replicas = 3
		type sent struct {
			stamp db.EventHLCTimestamp
			from  int
		}
		var (
			clocks [replicas]db.EventHLCTimestamp
			skew   [replicas]int64
			wall   = hlcBaseMS
			inbox  []sent
		)
		for i := range skew {
			skew[i] = hegel.Draw(ht, hegel.Integers[int64](-50, 50))
		}
		steps := hegel.Draw(ht, hegel.Integers(1, 40))
		for range steps {
			// Wall time never goes backwards globally, but may stall.
			wall += hegel.Draw(ht, hegel.Integers[int64](0, 3))
			node := hegel.Draw(ht, hegel.Integers(0, replicas-1))
			now := time.UnixMilli(wall + skew[node])
			before := clocks[node]
			if len(inbox) > 0 && hegel.Draw(ht, hegel.Booleans()) {
				i := hegel.Draw(ht, hegel.Integers(0, len(inbox)-1))
				msg := inbox[i]
				inbox = append(inbox[:i], inbox[i+1:]...)
				clocks[node] = db.AdvanceEventHLC(clocks[node], msg.stamp, now)
				if db.CompareEventHLC(clocks[node], msg.stamp) <= 0 {
					ht.Fatalf("replica %d applied %+v from %d but its clock is %+v", node, msg.stamp, msg.from, clocks[node])
				}
			} else {
				clocks[node] = db.NextEventHLCValue(clocks[node], now)
				inbox = append(inbox, sent{stamp: clocks[node], from: node})
			}
			if db.CompareEventHLC(clocks[node], before) <= 0 {
				ht.Fatalf("replica %d clock went from %+v to %+v", node, before, clocks[node])
			}
		}
	}, hegel.WithTestCases(200), hegel.WithDatabase(t.TempDir()))
}
