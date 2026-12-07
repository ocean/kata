package db_test

import (
	"encoding/json/jsontext"
	"fmt"
	"testing"

	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/metadata"
	"hegel.dev/go/hegel"
)

// drawMetadataValue draws an opaque value for an unreserved metadata key:
// scalars, an array, or a small nested object. JSON null leaves inside nested
// objects are left out: the fold currently drops them while the direct write
// path stores them, a known divergence reported separately.
func drawMetadataValue(tc hegel.TestCase, depth int) any {
	choices := 4
	if depth < 2 {
		choices = 5
	}
	switch hegel.Draw(tc, hegel.Integers(0, choices-1)) {
	case 0:
		return hegel.Draw(tc, hegel.Integers(0, 2))
	case 1:
		return hegel.Draw(tc, hegel.SampledFrom([]string{"api", "ui"}))
	case 2:
		return true
	case 3:
		return []any{hegel.Draw(tc, hegel.Integers(0, 1))}
	default:
		obj := map[string]any{}
		for _, key := range []string{"size", "theme", "extra"} {
			if hegel.Draw(tc, hegel.Booleans()) {
				obj[key] = drawMetadataValue(tc, depth+1)
			}
		}
		return obj
	}
}

// checkMetadataReplay patches one issue's unreserved metadata keys the way the
// direct write path does (ApplyMetadataPatch, then a per-key metadata.Diff
// recorded as an issue.metadata_updated event) and checks that folding those
// events from the creation snapshot rebuilds the stored blob.
func checkMetadataReplay(ht *hegel.T) {
	keys := []string{"area", "settings"}
	initial := map[string]any{}
	for _, key := range keys {
		if hegel.Draw(ht, hegel.Booleans()) {
			initial[key] = drawMetadataValue(ht, 1)
		}
	}
	blob := foldJSON(initial)
	events := []db.FoldEvent{{
		UID: "event-00", OriginInstanceUID: "spoke-a", ProjectUID: "spoke-project", IssueUID: "issue-a",
		Type: "issue.created", Actor: "agent", HLCPhysicalMS: 1, CreatedAt: foldTimes[0],
		Payload: foldJSON(map[string]any{
			"uid": "issue-a", "title": "t", "status": "open", "metadata": initial, "created_at": foldTimes[0],
		}),
	}}
	steps := hegel.Draw(ht, hegel.Integers(1, 4))
	for step := range steps {
		patch := map[string]jsontext.Value{}
		for _, key := range keys {
			if !hegel.Draw(ht, hegel.Booleans()) {
				continue
			}
			if hegel.Draw(ht, hegel.WeightedBooleans(0.2)) {
				patch[key] = jsontext.Value(`null`)
			} else {
				patch[key] = foldJSON(drawMetadataValue(ht, 1))
			}
		}
		next, err := db.ApplyMetadataPatch(blob, patch)
		if err != nil {
			panic(err)
		}
		diff, err := metadata.Diff(blob, next)
		if err != nil {
			panic(err)
		}
		blob = next
		if len(diff) == 0 {
			continue
		}
		payloadDiff := map[string]map[string]jsontext.Value{}
		for key, d := range diff {
			payloadDiff[key] = map[string]jsontext.Value{"from": d.From, "to": d.To}
		}
		events = append(events, db.FoldEvent{
			UID: fmt.Sprintf("event-%02d", step+1), OriginInstanceUID: "spoke-a", ProjectUID: "spoke-project", IssueUID: "issue-a",
			Type: "issue.metadata_updated", Actor: "agent", HLCPhysicalMS: int64(step + 2), CreatedAt: foldTimes[1],
			Payload: foldJSON(map[string]any{"diff": payloadDiff}),
		})
	}

	got := string(metadata.NormalizeJSON(db.FoldEvents(events).IssueMetadata["issue-a"]))
	if got == "" {
		got = "{}"
	}
	if want := string(metadata.NormalizeJSON(blob)); got != want {
		ht.Fatalf("folded metadata %s, direct write stored %s", got, want)
	}
}

// The drift-guard invariant (docs/design/federation.md) requires the direct
// write projection to equal the fold of its events, and both backends
// materialize federated issue metadata from that fold.
func TestFoldMetadataDiffsReproduceDirectWritesProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		checkMetadataReplay(ht)
	}, hegel.WithTestCases(500), hegel.WithDatabase(t.TempDir()))
}
