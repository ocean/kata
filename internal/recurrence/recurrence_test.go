package recurrence

import (
	"testing"
	// Embed zones as the kata binary does: trimmed test binaries cannot
	// fall back to the Go installation's copy.
	_ "time/tzdata"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWalk_WeeklyDailyMonthly(t *testing.T) {
	cases := []struct {
		rule    string
		dtstart string
		tz      string
		after   string
		want    string
	}{
		{"FREQ=DAILY", "2026-05-15", "UTC", "2026-05-15", "2026-05-16"},
		{"FREQ=WEEKLY", "2026-05-15", "UTC", "2026-05-15", "2026-05-22"},
		{"FREQ=MONTHLY;BYMONTHDAY=15", "2026-05-15", "UTC", "2026-05-15", "2026-06-15"},
		{"FREQ=WEEKLY;BYDAY=MO,WE,FR", "2026-05-11", "UTC", "2026-05-11", "2026-05-13"},
		{"FREQ=MONTHLY;BYDAY=-1FR", "2026-05-29", "UTC", "2026-05-29", "2026-06-26"},
		{"FREQ=WEEKLY;INTERVAL=2", "2026-05-15", "UTC", "2026-05-15", "2026-05-29"},
	}
	for _, c := range cases {
		t.Run(c.rule, func(t *testing.T) {
			next, err := Walk(c.rule, c.dtstart, c.tz, c.after)
			require.NoError(t, err)
			require.NotNil(t, next)
			assert.Equal(t, c.want, *next)
		})
	}
}

func TestWalk_ExhaustedReturnsNil(t *testing.T) {
	next, err := Walk("FREQ=DAILY;COUNT=2", "2026-05-15", "UTC", "2026-05-16")
	require.NoError(t, err)
	assert.Nil(t, next, "after COUNT exhausted, Walk returns (nil, nil)")
}

func TestWalk_RespectsUNTIL(t *testing.T) {
	next, err := Walk("FREQ=DAILY;UNTIL=20260520T000000Z", "2026-05-15", "UTC", "2026-05-20")
	require.NoError(t, err)
	assert.Nil(t, next)
}

func TestWalk_InvalidRRuleReturnsError(t *testing.T) {
	_, err := Walk("FREQ=BOGUS", "2026-05-15", "UTC", "2026-05-15")
	assert.Error(t, err)
}

func TestWalk_HonorsTimezoneForBoundaries(t *testing.T) {
	next, err := Walk("FREQ=WEEKLY;BYDAY=MO", "2026-05-11", "America/New_York", "2026-05-11")
	require.NoError(t, err)
	require.NotNil(t, next)
	assert.Equal(t, "2026-05-18", *next)
}

func TestWalk_StripsSubDailyOccurrences(t *testing.T) {
	// FREQ=HOURLY;COUNT=24 fires 24 times within the dtstart day (2026-05-15).
	// Walk("after=2026-05-15") must skip all intra-day results and return the
	// first occurrence on 2026-05-16 — or nil if COUNT exhausts within the day.
	// With COUNT=24 and dtstart at midnight, the last occurrence is at 23:00 on
	// 2026-05-15, so the series is exhausted before reaching 2026-05-16.
	next, err := Walk("FREQ=HOURLY;COUNT=24", "2026-05-15", "UTC", "2026-05-15")
	require.NoError(t, err)
	// COUNT=24 exhausts on 2026-05-15; no next date crosses into 2026-05-16.
	assert.Nil(t, next, "HOURLY;COUNT=24 should be exhausted before reaching the next calendar day")

	// With COUNT=25 the 25th occurrence lands on 2026-05-16 at 00:00.
	next2, err := Walk("FREQ=HOURLY;COUNT=25", "2026-05-15", "UTC", "2026-05-15")
	require.NoError(t, err)
	require.NotNil(t, next2)
	assert.Equal(t, "2026-05-16", *next2, "25th hourly occurrence crosses into the next day")
}

// rrule-go v1.8.2 indexes its weekday mask without a bounds check when a
// month-scoped BYDAY ordinal leaves the month (n <= -6 or n >= 8), and its
// Easter mask when BYEASTER moves outside the year. Walk must reject those
// rules with an error instead of panicking during expansion.
func TestWalk_RejectsRulesThatCrashExpansion(t *testing.T) {
	rules := []string{
		"FREQ=MONTHLY;BYDAY=-6MO",
		"FREQ=MONTHLY;BYDAY=10MO",
		"FREQ=MONTHLY;BYDAY=53MO",
		"FREQ=MONTHLY;BYDAY=1FR,-53MO",
		"FREQ=YEARLY;BYMONTH=12;BYDAY=8MO",
		"FREQ=YEARLY;BYMONTH=1;BYDAY=-6MO",
		"FREQ=DAILY;BYEASTER=-100",
		"FREQ=YEARLY;BYEASTER=-81",
		"FREQ=YEARLY;BYEASTER=0,258",
	}
	for _, rule := range rules {
		t.Run(rule, func(t *testing.T) {
			var (
				next *string
				err  error
			)
			require.NotPanics(t, func() {
				next, err = Walk(rule, "2026-05-15", "UTC", "2026-05-15")
			})
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "expand rrule", "rejected up front, not by the panic guard")
			assert.Nil(t, next)
		})
	}
}

// Month-scoped ordinals 6 and 7 do not panic, but no date can match them,
// so they are rejected with the other out-of-range ordinals instead of
// scanning to rrule-go's year limit.
func TestWalk_RejectsMonthScopedOrdinalsBeyondFive(t *testing.T) {
	for _, rule := range []string{"FREQ=MONTHLY;BYDAY=6MO", "FREQ=YEARLY;BYMONTH=3;BYDAY=-7TU"} {
		_, err := Walk(rule, "2026-05-15", "UTC", "2026-05-15")
		require.ErrorContains(t, err, "BYDAY ordinal", rule)
	}
}

func TestWalk_AcceptsInRangeOrdinals(t *testing.T) {
	cases := []struct {
		rule string
		want string
	}{
		{"FREQ=MONTHLY;BYDAY=5FR", "2026-05-29"},
		{"FREQ=MONTHLY;BYDAY=-5FR", "2026-05-01"},
		{"FREQ=YEARLY;BYMONTH=6;BYDAY=1MO", "2026-06-01"},
		// Without BYMONTH a YEARLY ordinal counts within the whole year.
		{"FREQ=YEARLY;BYDAY=53TH", "2026-12-31"},
		{"FREQ=YEARLY;BYDAY=-53TH", "2032-01-01"},
	}
	for _, c := range cases {
		t.Run(c.rule, func(t *testing.T) {
			next, err := Walk(c.rule, "2026-05-01", "UTC", "2026-04-30")
			require.NoError(t, err)
			require.NotNil(t, next)
			assert.Equal(t, c.want, *next)
		})
	}
}

// Easter falls between 0-based year days 80 and 115, and rrule-go's Easter
// mask is yearlen+7 long, so offsets from -80 to 257 stay inside it in every
// year. Those rules keep working, Easter itself included.
func TestWalk_AcceptsEasterOffsetsInsideEveryYear(t *testing.T) {
	next, err := Walk("FREQ=YEARLY;BYEASTER=0", "2026-05-01", "UTC", "2026-04-30")
	require.NoError(t, err)
	require.NotNil(t, next)
	assert.Equal(t, "2027-03-28", *next)

	// The extremes meet the earliest Easter (22 March 2285) and the latest
	// (25 April 2038), where the mask has the least room. In 2038 Easter+257
	// falls after 31 December, so that year has no date and the next is
	// Easter 2039 (10 April) + 257 days.
	cases := []struct {
		rule, dtstart, want string
	}{
		{"FREQ=YEARLY;BYEASTER=-80", "2285-01-01", "2285-01-01"},
		{"FREQ=YEARLY;BYEASTER=257", "2038-01-01", "2039-12-23"},
	}
	for _, c := range cases {
		t.Run(c.rule, func(t *testing.T) {
			next, err := Walk(c.rule, c.dtstart, "UTC", "2000-01-01")
			require.NoError(t, err)
			require.NotNil(t, next)
			assert.Equal(t, c.want, *next)
		})
	}
}

func TestRecoverExpansion_TurnsPanicIntoError(t *testing.T) {
	err := recoverExpansion(func() error { panic("boom") })
	require.ErrorContains(t, err, "boom")
}
