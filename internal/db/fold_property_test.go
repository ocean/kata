package db_test

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"reflect"
	"testing"

	"go.kenn.io/kata/internal/db"
	"hegel.dev/go/hegel"
)

var (
	foldIssueUIDs   = []string{"issue-a", "issue-b"}
	foldOrigins     = []string{"hub", "spoke-a", "spoke-b"}
	foldProjects    = []string{"hub-project", "spoke-project"}
	foldActors      = []string{"agent", "worker", "reviewer"}
	foldLabels      = []string{"bug", "ui", "needs-review"}
	foldCommentUIDs = []string{"comment-1", "comment-2"}
	foldTimes       = []string{
		"2026-05-23T12:00:00.000Z", "2026-05-23T12:00:01.000Z",
		"2026-05-23T12:00:02.000Z", "2026-05-23T12:00:03.000Z",
	}
	foldEventTypes = []string{
		"issue.created", "issue.snapshot", "issue.updated",
		"issue.assigned", "issue.unassigned",
		"issue.priority_set", "issue.priority_cleared",
		"issue.closed", "issue.reopened", "issue.soft_deleted", "issue.restored",
		"issue.commented", "issue.comment_edited",
		"issue.labeled", "issue.unlabeled",
		"issue.linked", "issue.unlinked", "issue.links_changed",
		"issue.moved", "issue.moved", "issue.metadata_updated",
		"project.metadata_updated", "project.author_rewritten",
	}
)

func foldJSON(v any) jsontext.Value {
	raw, err := json.Marshal(v, json.Deterministic(true))
	if err != nil {
		panic(err)
	}
	return raw
}

func drawFoldMetadataValue(tc hegel.TestCase) any {
	switch hegel.Draw(tc, hegel.Integers(0, 3)) {
	case 0:
		return hegel.Draw(tc, hegel.Integers(0, 2))
	case 1:
		return hegel.Draw(tc, hegel.SampledFrom([]string{"api", "ui"}))
	case 2:
		return map[string]any{"size": hegel.Draw(tc, hegel.Integers(0, 2))}
	default:
		return []any{hegel.Draw(tc, hegel.Integers(0, 2))}
	}
}

func drawFoldMetadataDiff(tc hegel.TestCase) map[string]any {
	diff := map[string]any{}
	for _, key := range []string{"area", "settings"} {
		if !hegel.Draw(tc, hegel.Booleans()) {
			continue
		}
		var from, to any
		if hegel.Draw(tc, hegel.Booleans()) {
			from = drawFoldMetadataValue(tc)
		}
		if hegel.Draw(tc, hegel.WeightedBooleans(0.8)) {
			to = drawFoldMetadataValue(tc)
		}
		diff[key] = map[string]any{"from": from, "to": to}
	}
	return diff
}

func drawFoldDocument(tc hegel.TestCase, issueUID string) map[string]any {
	doc := map[string]any{
		"uid":        issueUID,
		"short_id":   hegel.Draw(tc, hegel.SampledFrom([]string{"abcd", "efgh"})),
		"title":      hegel.Draw(tc, hegel.SampledFrom([]string{"first", "second"})),
		"body":       hegel.Draw(tc, hegel.SampledFrom([]string{"", "body"})),
		"author":     hegel.Draw(tc, hegel.SampledFrom(foldActors)),
		"status":     hegel.Draw(tc, hegel.SampledFrom([]string{"open", "closed"})),
		"created_at": hegel.Draw(tc, hegel.SampledFrom(foldTimes)),
		"metadata":   map[string]any{"area": drawFoldMetadataValue(tc)},
	}
	if hegel.Draw(tc, hegel.Booleans()) {
		doc["owner"] = hegel.Draw(tc, hegel.SampledFrom(foldActors))
	}
	if hegel.Draw(tc, hegel.Booleans()) {
		doc["labels"] = []string{hegel.Draw(tc, hegel.SampledFrom(foldLabels))}
	}
	if hegel.Draw(tc, hegel.Booleans()) {
		doc["links"] = []map[string]any{{
			"type":         hegel.Draw(tc, hegel.SampledFrom([]string{"blocks", "related", "parent"})),
			"to_issue_uid": hegel.Draw(tc, hegel.SampledFrom(foldIssueUIDs)),
			"incoming":     hegel.Draw(tc, hegel.Booleans()),
		}}
	}
	if hegel.Draw(tc, hegel.Booleans()) {
		doc["comments"] = []map[string]any{{
			"comment_uid": hegel.Draw(tc, hegel.SampledFrom(foldCommentUIDs)),
			"author":      hegel.Draw(tc, hegel.SampledFrom(foldActors)),
			"body":        hegel.Draw(tc, hegel.SampledFrom([]string{"hello", "edited"})),
			"created_at":  hegel.Draw(tc, hegel.SampledFrom(foldTimes)),
		}}
	}
	return doc
}

func drawFoldPayload(tc hegel.TestCase, eventType, issueUID string) map[string]any {
	actor := func() string { return hegel.Draw(tc, hegel.SampledFrom(foldActors)) }
	when := func() string { return hegel.Draw(tc, hegel.SampledFrom(foldTimes)) }
	other := func() string { return hegel.Draw(tc, hegel.SampledFrom(foldIssueUIDs)) }
	switch eventType {
	case "issue.created", "issue.snapshot":
		return drawFoldDocument(tc, issueUID)
	case "issue.updated":
		p := map[string]any{"updated_at": when()}
		if hegel.Draw(tc, hegel.Booleans()) {
			p["title"] = hegel.Draw(tc, hegel.SampledFrom([]string{"first", "second", "third"}))
		}
		if hegel.Draw(tc, hegel.Booleans()) {
			p["status"] = hegel.Draw(tc, hegel.SampledFrom([]string{"open", "closed"}))
		}
		if hegel.Draw(tc, hegel.Booleans()) {
			p["priority"] = hegel.Draw(tc, hegel.Integers(0, 4))
		}
		return p
	case "issue.assigned":
		p := map[string]any{"owner": actor()}
		if hegel.Draw(tc, hegel.Booleans()) {
			p["assignment_expires_on"] = "2026-06-01"
		}
		return p
	case "issue.priority_set":
		return map[string]any{"priority": hegel.Draw(tc, hegel.Integers(0, 4))}
	case "issue.closed":
		return map[string]any{"reason": hegel.Draw(tc, hegel.SampledFrom([]string{"done", "wontfix"})), "closed_at": when()}
	case "issue.commented":
		return map[string]any{
			"comment_uid": hegel.Draw(tc, hegel.SampledFrom(foldCommentUIDs)),
			"author":      actor(),
			"body":        hegel.Draw(tc, hegel.SampledFrom([]string{"hello", "edited"})),
			"created_at":  when(),
		}
	case "issue.comment_edited":
		return map[string]any{
			"comment_uid": hegel.Draw(tc, hegel.SampledFrom(foldCommentUIDs)),
			"body":        hegel.Draw(tc, hegel.SampledFrom([]string{"hello", "edited", "redacted"})),
			"edited_at":   when(),
		}
	case "issue.labeled", "issue.unlabeled":
		return map[string]any{"label": hegel.Draw(tc, hegel.SampledFrom(foldLabels))}
	case "issue.linked", "issue.unlinked":
		return map[string]any{
			"type":     hegel.Draw(tc, hegel.SampledFrom([]string{"blocks", "related", "parent"})),
			"from_uid": issueUID,
			"to_uid":   other(),
		}
	case "issue.links_changed":
		p := map[string]any{}
		if hegel.Draw(tc, hegel.Booleans()) {
			p["parent_set_uid"] = other()
		}
		if hegel.Draw(tc, hegel.Booleans()) {
			p["blocks_added_uids"] = []string{other()}
		}
		if hegel.Draw(tc, hegel.Booleans()) {
			p["related_removed_uids"] = []string{other()}
		}
		return p
	case "issue.moved":
		p := map[string]any{
			"to_project_uid": hegel.Draw(tc, hegel.SampledFrom(foldProjects)),
			"to_short_id":    hegel.Draw(tc, hegel.SampledFrom([]string{"abcd", "wxyz"})),
		}
		if hegel.Draw(tc, hegel.Booleans()) {
			p["snapshot"] = drawFoldDocument(tc, issueUID)
		}
		return p
	case "issue.metadata_updated", "project.metadata_updated":
		return map[string]any{"diff": drawFoldMetadataDiff(tc)}
	case "project.author_rewritten":
		return map[string]any{"from": actor(), "to": actor()}
	default:
		return map[string]any{}
	}
}

// drawFoldEvents draws a small event log over a few issues, origins and
// projects. Event UIDs are unique, as the content-hash check guarantees before
// any event is folded, while HLC parts collide often so the origin and event
// UID tie-breakers matter.
func drawFoldEvents(tc hegel.TestCase) []db.FoldEvent {
	n := hegel.Draw(tc, hegel.Integers(1, 20))
	events := make([]db.FoldEvent, n)
	for i := range events {
		eventType := hegel.Draw(tc, hegel.SampledFrom(foldEventTypes))
		issueUID := hegel.Draw(tc, hegel.SampledFrom(foldIssueUIDs))
		if eventType == "project.metadata_updated" || eventType == "project.author_rewritten" {
			issueUID = ""
		}
		events[i] = db.FoldEvent{
			UID:               fmt.Sprintf("event-%02d", i),
			OriginInstanceUID: hegel.Draw(tc, hegel.SampledFrom(foldOrigins)),
			ProjectUID:        hegel.Draw(tc, hegel.SampledFrom(foldProjects)),
			IssueUID:          issueUID,
			Type:              eventType,
			Actor:             hegel.Draw(tc, hegel.SampledFrom(foldActors)),
			HLCPhysicalMS:     hegel.Draw(tc, hegel.Integers[int64](1, 4)),
			HLCCounter:        hegel.Draw(tc, hegel.Integers[int64](0, 1)),
			CreatedAt:         hegel.Draw(tc, hegel.SampledFrom(foldTimes)),
			Payload:           foldJSON(drawFoldPayload(tc, eventType, issueUID)),
		}
	}
	return events
}

// The federation design states that the fold is commutative after sort: any
// two replicas holding the same events compute identical state regardless of
// arrival order (docs/design/federation.md, "Why Federation Converges"). The
// whole projection, including warnings and status provenance, must match.
func TestFoldIsIndependentOfArrivalOrderProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		events := drawFoldEvents(ht)
		arrived := append([]db.FoldEvent(nil), events...)
		for i := len(arrived) - 1; i > 0; i-- {
			j := hegel.Draw(ht, hegel.Integers(0, i))
			arrived[i], arrived[j] = arrived[j], arrived[i]
		}

		want := db.FoldEvents(events)
		got := db.FoldEvents(arrived)
		if !reflect.DeepEqual(got, want) {
			ht.Fatalf("projection depends on arrival order:\nin order: %+v\narrived:  %+v", want, got)
		}
	}, hegel.WithTestCases(1000), hegel.WithDatabase(t.TempDir()))
}
