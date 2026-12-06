package db_test

import (
	"slices"
	"testing"
	"time"

	"go.kenn.io/kata/internal/db"
	"hegel.dev/go/hegel"
)

// PageClosedUIIssues keeps the first openLimit open issues in their order and
// the closedLimit newest closes, newest first with the higher ID winning a
// tie and undated closes last, and counts every closed issue. The reference
// below restates that contract plainly; close times come from a few seconds
// so ties are common.
func TestPageClosedUIIssuesMatchesReferenceProperty(t *testing.T) {
	base := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	hegel.Test(t, func(ht *hegel.T) {
		count := hegel.Draw(ht, hegel.Integers(0, 40))
		ids := hegel.Draw(ht, hegel.UniqueLists(hegel.Integers[int64](1, 1000)).MinSize(count).MaxSize(count))
		issues := make([]db.UIIssue, count)
		for i, id := range ids {
			issue := db.UIIssue{}
			issue.ID = id
			issue.Status = "open"
			if hegel.Draw(ht, hegel.Booleans()) {
				issue.Status = "closed"
				if hegel.Draw(ht, hegel.WeightedBooleans(0.85)) {
					at := base.Add(time.Duration(hegel.Draw(ht, hegel.Integers(0, 4))) * time.Second)
					issue.ClosedAt = &at
				}
			}
			issues[i] = issue
		}
		openLimit := hegel.Draw(ht, hegel.Integers(-1, 45))
		closedLimit := hegel.Draw(ht, hegel.Integers(1, 45))

		input := slices.Clone(issues)
		got, total := db.PageClosedUIIssues(issues, openLimit, closedLimit)
		if !slices.EqualFunc(issues, input, sameIssue) {
			ht.Fatalf("input was modified")
		}

		var wantOpen, closed []db.UIIssue
		for _, issue := range input {
			if issue.Status != "closed" {
				if openLimit <= 0 || len(wantOpen) < openLimit {
					wantOpen = append(wantOpen, issue)
				}
				continue
			}
			closed = append(closed, issue)
		}
		newer := func(a, b db.UIIssue) bool {
			switch {
			case a.ClosedAt == nil && b.ClosedAt == nil:
				return a.ID > b.ID
			case a.ClosedAt == nil:
				return false
			case b.ClosedAt == nil:
				return true
			case !a.ClosedAt.Equal(*b.ClosedAt):
				return a.ClosedAt.After(*b.ClosedAt)
			default:
				return a.ID > b.ID
			}
		}
		// Selection sort: obviously correct, and n is small.
		for i := range closed {
			for j := i + 1; j < len(closed); j++ {
				if newer(closed[j], closed[i]) {
					closed[i], closed[j] = closed[j], closed[i]
				}
			}
		}
		want := append(wantOpen, closed[:min(closedLimit, len(closed))]...)

		if total != len(closed) {
			ht.Fatalf("total = %d, want %d closed", total, len(closed))
		}
		if !slices.EqualFunc(got, want, sameIssue) {
			ht.Fatalf("page = %v\nwant   %v", pageIDs(got), pageIDs(want))
		}
	}, hegel.WithTestCases(1000), hegel.WithDatabase(t.TempDir()))
}

func sameIssue(a, b db.UIIssue) bool {
	return a.ID == b.ID && a.Status == b.Status && (a.ClosedAt == nil) == (b.ClosedAt == nil) &&
		(a.ClosedAt == nil || a.ClosedAt.Equal(*b.ClosedAt))
}

func pageIDs(issues []db.UIIssue) []int64 {
	ids := make([]int64, len(issues))
	for i, issue := range issues {
		ids[i] = issue.ID
	}
	return ids
}
