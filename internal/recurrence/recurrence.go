// Package recurrence wraps github.com/teambition/rrule-go behind a small,
// date-string-oriented API. Rules are RFC-5545 RRULE strings; DTSTART
// and "after" are YYYY-MM-DD dates interpreted in the rule's IANA timezone.
package recurrence

import (
	"fmt"
	"strings"
	"time"

	"github.com/teambition/rrule-go"
)

const dateFmt = "2006-01-02"

// maxMonthOrdinal is the largest BYDAY ordinal that can name a weekday
// inside one month: no month has a sixth Monday.
const maxMonthOrdinal = 5

// BYEASTER offsets index rrule-go's Easter mask, which is yearlen+7 long, at
// Easter's 0-based year day plus the offset. Easter falls between year day
// 80 (22 March) and 115 (25 April in a leap year), so only offsets from -80
// to 257 stay inside the mask in every year.
const (
	minEasterOffset = -80
	maxEasterOffset = 257
)

// Walk returns the next occurrence date strictly after `after`.
// Returns (nil, nil) when the series is exhausted (UNTIL/COUNT reached).
// Returns (nil, err) when the rule cannot be parsed or expanded.
func Walk(rule, dtstart, tz, after string) (*string, error) {
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, fmt.Errorf("load timezone %q: %w", tz, err)
	}
	dt, err := time.ParseInLocation(dateFmt, dtstart, loc)
	if err != nil {
		return nil, fmt.Errorf("parse dtstart %q: %w", dtstart, err)
	}
	afterDate, err := time.ParseInLocation(dateFmt, after, loc)
	if err != nil {
		return nil, fmt.Errorf("parse after %q: %w", after, err)
	}

	var next *string
	err = recoverExpansion(func() error {
		var walkErr error
		next, walkErr = walk(rule, dt, loc, afterDate)
		return walkErr
	})
	if err != nil {
		return nil, err
	}
	return next, nil
}

func walk(rule string, dt time.Time, loc *time.Location, afterDate time.Time) (*string, error) {
	opt, err := rrule.StrToROption(rule)
	if err != nil {
		return nil, fmt.Errorf("parse rrule %q: %w", rule, err)
	}
	if err := checkExpandable(rule, opt); err != nil {
		return nil, err
	}
	opt.Dtstart = dt
	r, err := rrule.NewRRule(*opt)
	if err != nil {
		return nil, fmt.Errorf("build rrule: %w", err)
	}

	// Walk advances by date, not by sub-day occurrence. If the RRULE has
	// sub-day components (FREQ=HOURLY, BYHOUR, etc.), r.After may return a
	// time on the same calendar date as afterDate. Skip any same-date (or
	// earlier) results by advancing until we get a strictly-later date or
	// the series is exhausted.
	afterFormatted := afterDate.Format(dateFmt)
	n := r.After(afterDate, false)
	for !n.IsZero() {
		cand := n.In(loc).Format(dateFmt)
		if cand > afterFormatted {
			// cand > afterFormatted is a safe lexicographic comparison for
			// YYYY-MM-DD strings — equivalent to a calendar-date comparison.
			return &cand, nil
		}
		// Same day or earlier — advance past this sub-day occurrence.
		n = r.After(n, false)
	}
	return nil, nil
}

// checkExpandable rejects parts that rrule-go v1.8.2 parses but cannot
// expand. A month-scoped BYDAY ordinal (FREQ=MONTHLY, or FREQ=YEARLY with
// BYMONTH) of -6 or below, or 8 and above, indexes past rrule-go's weekday
// mask and panics; 6 and 7 never match a date. BYEASTER is a non-RFC
// extension whose mask index panics for offsets outside -80 to 257.
func checkExpandable(rule string, opt *rrule.ROption) error {
	for _, offset := range opt.Byeaster {
		if offset < minEasterOffset || offset > maxEasterOffset {
			return fmt.Errorf("parse rrule %q: BYEASTER offset %d is out of range; allowed %d to %d",
				rule, offset, minEasterOffset, maxEasterOffset)
		}
	}
	monthScoped := opt.Freq == rrule.MONTHLY || opt.Freq == rrule.YEARLY && len(opt.Bymonth) > 0
	if !monthScoped {
		return nil
	}
	for _, day := range opt.Byweekday {
		if n := day.N(); n > maxMonthOrdinal || n < -maxMonthOrdinal {
			scope := "FREQ=MONTHLY"
			if opt.Freq == rrule.YEARLY {
				scope = "FREQ=YEARLY with BYMONTH"
			}
			return fmt.Errorf("parse rrule %q: BYDAY ordinal %s is out of range; %s allows -%d to -1 and 1 to %d",
				rule, strings.TrimPrefix(day.String(), "+"), scope, maxMonthOrdinal, maxMonthOrdinal)
		}
	}
	return nil
}

// recoverExpansion runs fn and converts a panic inside rrule-go into an
// error, so a rule the checks above miss cannot crash the daemon.
func recoverExpansion(fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("expand rrule: %v", r)
		}
	}()
	return fn()
}

// Next returns the first occurrence on or after dtstart — useful when
// materializing the initial instance of a fresh recurrence.
func Next(rule, dtstart, tz string) (*string, error) {
	loc, err := time.LoadLocation(tz)
	if err != nil {
		return nil, err
	}
	dt, err := time.ParseInLocation(dateFmt, dtstart, loc)
	if err != nil {
		return nil, err
	}
	prev := dt.AddDate(0, 0, -1).Format(dateFmt)
	return Walk(rule, dtstart, tz, prev)
}
