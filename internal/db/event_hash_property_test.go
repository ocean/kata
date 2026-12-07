package db_test

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"slices"
	"strings"
	"testing"

	"go.kenn.io/kata/internal/db"
	"hegel.dev/go/hegel"
)

// drawHashJSON draws a JSON value and writes it with keys in a drawn order and
// drawn insignificant whitespace, returning the text and its decoded value.
func drawHashJSON(tc hegel.TestCase, depth int) string {
	space := func() string { return hegel.Draw(tc, hegel.SampledFrom([]string{"", " ", "\n\t"})) }
	kind := hegel.Draw(tc, hegel.Integers(0, 5))
	if depth >= 2 {
		kind = hegel.Draw(tc, hegel.Integers(0, 3))
	}
	switch kind {
	case 0:
		return hegel.Draw(tc, hegel.SampledFrom([]string{"0", "-1", "12", "1.5", "1e3", "12345678901234567890"}))
	case 1:
		raw, err := json.Marshal(hegel.Draw(tc, hegel.SampledFrom([]string{"", "a", "<tag>", "é", "line\nbreak", "\u2028"})))
		if err != nil {
			panic(err)
		}
		return string(raw)
	case 2:
		return hegel.Draw(tc, hegel.SampledFrom([]string{"true", "false"}))
	case 3:
		return "null"
	case 4:
		n := hegel.Draw(tc, hegel.Integers(0, 3))
		parts := make([]string, n)
		for i := range parts {
			parts[i] = space() + drawHashJSON(tc, depth+1) + space()
		}
		return "[" + strings.Join(parts, ",") + "]"
	default:
		keys := hegel.Draw(tc, hegel.UniqueLists(hegel.SampledFrom([]string{"a", "b", "title", "Z", "é", "<k>"})).MaxSize(4))
		parts := make([]string, len(keys))
		for i, key := range keys {
			name, err := json.Marshal(key)
			if err != nil {
				panic(err)
			}
			parts[i] = space() + string(name) + space() + ":" + space() + drawHashJSON(tc, depth+1)
		}
		return "{" + strings.Join(parts, ",") + space() + "}"
	}
}

// reorderJSON rewrites raw with every object's keys in reverse order and
// whitespace added, keeping the value and number literals the same.
func reorderJSON(raw string) string {
	dec := jsontext.NewDecoder(strings.NewReader(raw))
	var write func() string
	write = func() string {
		tok, err := dec.ReadToken()
		if err != nil {
			panic(err)
		}
		switch tok.Kind() {
		case '{':
			var members []string
			for dec.PeekKind() != '}' {
				key, err := dec.ReadToken()
				if err != nil {
					panic(err)
				}
				name, err := jsontext.AppendQuote(nil, key.String())
				if err != nil {
					panic(err)
				}
				members = append(members, string(name)+" : "+write())
			}
			if _, err := dec.ReadToken(); err != nil {
				panic(err)
			}
			slices.Reverse(members)
			return "{ " + strings.Join(members, " ,\n") + " }"
		case '[':
			var items []string
			for dec.PeekKind() != ']' {
				items = append(items, write())
			}
			if _, err := dec.ReadToken(); err != nil {
				panic(err)
			}
			return "[ " + strings.Join(items, " , ") + " ]"
		case '"':
			quoted, err := jsontext.AppendQuote(nil, tok.String())
			if err != nil {
				panic(err)
			}
			return string(quoted)
		default:
			return tok.String()
		}
	}
	return write()
}

func drawHashInput(tc hegel.TestCase) db.EventHashInput {
	in := db.EventHashInput{
		UID:               hegel.Draw(tc, hegel.SampledFrom([]string{"event-a", "event-b"})),
		OriginInstanceUID: hegel.Draw(tc, hegel.SampledFrom([]string{"hub", "spoke-a"})),
		ProjectUID:        hegel.Draw(tc, hegel.SampledFrom([]string{"hub-project", "spoke-project"})),
		ProjectName:       hegel.Draw(tc, hegel.SampledFrom([]string{"hub-project", "renamed-project"})),
		Type:              hegel.Draw(tc, hegel.SampledFrom([]string{"issue.updated", "issue.commented"})),
		Actor:             hegel.Draw(tc, hegel.SampledFrom([]string{"agent", "worker"})),
		HLCPhysicalMS:     hegel.Draw(tc, hegel.Integers[int64](1, 3)),
		HLCCounter:        hegel.Draw(tc, hegel.Integers[int64](0, 2)),
		CreatedAt:         hegel.Draw(tc, hegel.SampledFrom([]string{"2026-05-23T12:00:00.000Z", "2026-05-23T12:00:01.000Z"})),
	}
	if hegel.Draw(tc, hegel.Booleans()) {
		issue := hegel.Draw(tc, hegel.SampledFrom([]string{"issue-a", "issue-b"}))
		in.IssueUID = &issue
	}
	return in
}

// EventContentHash backs duplicate detection across replicas: a retried event
// must hash the same however its payload object was serialized, and the
// canonical payload must be a fixed point that still means the same JSON.
func TestEventContentHashIgnoresPayloadSerializationProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		in := drawHashInput(ht)
		raw := "{" + `"p":` + drawHashJSON(ht, 0) + "}"
		in.Payload = jsontext.Value(raw)
		other := in
		other.Payload = jsontext.Value(reorderJSON(raw))
		// The project name is display-only and excluded from the hash.
		other.ProjectName = "another-name"

		want, err := db.EventContentHash(in)
		if err != nil {
			ht.Fatalf("hash %s: %v", raw, err)
		}
		got, err := db.EventContentHash(other)
		if err != nil {
			ht.Fatalf("hash %s: %v", other.Payload, err)
		}
		if got != want {
			ht.Fatalf("hash differs for the same payload:\n%s\n%s", raw, other.Payload)
		}

		canonical, err := db.CanonicalEventJSON(jsontext.Value(raw))
		if err != nil {
			ht.Fatalf("canonical %s: %v", raw, err)
		}
		again, err := db.CanonicalEventJSON(canonical)
		if err != nil {
			ht.Fatalf("canonical %s: %v", canonical, err)
		}
		if string(again) != string(canonical) {
			ht.Fatalf("canonical form is not stable: %s then %s", canonical, again)
		}
		var before, after any
		if err := json.Unmarshal([]byte(raw), &before); err != nil {
			panic(err)
		}
		if err := json.Unmarshal(canonical, &after); err != nil {
			ht.Fatalf("canonical form %s does not decode: %v", canonical, err)
		}
		if !jsonEqual(before, after) {
			ht.Fatalf("canonical form %s changed the value of %s", canonical, raw)
		}
	}, hegel.WithTestCases(500), hegel.WithDatabase(t.TempDir()))
}

// Any change to an event's identity or content must change its hash, or a
// conflicting event under a reused UID would pass as a harmless retry. The
// second event copies the first and changes one hashed field.
func TestEventContentHashSeparatesDifferentEventsProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		a := drawHashInput(ht)
		a.Payload = jsontext.Value(`{"p":` + drawHashJSON(ht, 0) + `}`)
		b := a
		field := hegel.Draw(ht, hegel.SampledFrom([]string{
			"uid", "origin", "project", "issue", "related", "type", "actor", "physical", "counter", "created_at", "payload",
		}))
		switch field {
		case "uid":
			b.UID += "-other"
		case "origin":
			b.OriginInstanceUID += "-other"
		case "project":
			b.ProjectUID += "-other"
		case "issue":
			if a.IssueUID == nil {
				issue := "issue-a"
				b.IssueUID = &issue
			} else {
				b.IssueUID = nil
			}
		case "related":
			related := "issue-c"
			b.RelatedIssueUID = &related
		case "type":
			b.Type += ".other"
		case "actor":
			b.Actor += "-other"
		case "physical":
			b.HLCPhysicalMS++
		case "counter":
			b.HLCCounter++
		case "created_at":
			b.CreatedAt = "2026-05-23T12:00:09.000Z"
		case "payload":
			other := `{"p":` + drawHashJSON(ht, 0) + `}`
			ca, errA := db.CanonicalEventJSON(a.Payload)
			cb, errB := db.CanonicalEventJSON(jsontext.Value(other))
			if errA != nil || errB != nil || string(ca) == string(cb) {
				return
			}
			b.Payload = jsontext.Value(other)
		}

		ha, err := db.EventContentHash(a)
		if err != nil {
			ht.Fatalf("hash: %v", err)
		}
		hb, err := db.EventContentHash(b)
		if err != nil {
			ht.Fatalf("hash: %v", err)
		}
		if ha == hb {
			ht.Fatalf("changing %s kept hash %s:\n%+v\n%+v", field, ha, a, b)
		}
	}, hegel.WithTestCases(500), hegel.WithDatabase(t.TempDir()))
}

func jsonEqual(a, b any) bool {
	ra, errA := json.Marshal(a, json.Deterministic(true))
	rb, errB := json.Marshal(b, json.Deterministic(true))
	return errA == nil && errB == nil && string(ra) == string(rb)
}
