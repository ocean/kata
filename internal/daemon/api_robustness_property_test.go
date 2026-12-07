package daemon_test

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"

	"go.kenn.io/kata/internal/testenv"
	"hegel.dev/go/hegel"
)

// Bad input is the caller's fault: the daemon must answer it with a 4xx
// carrying a stable error code (docs/reference/http-api.md, Errors), never a
// 5xx, and a refused request must write nothing (every mutation appends an
// event, so a refused one must leave the event feed where it was).
//
// Each case creates two fresh issues and sends one request to an issue,
// project, or global route, starting from a plausible request and then
// corrupting it: odd refs (short_id, qualified, ULID, lowercase ULID, the
// other issue, unknown and malformed text), odd query values, odd headers,
// and bodies that drop, retype, or add fields, or are not JSON at all.
func TestAPIRoutesRefuseBadInputWithoutServerErrorsProperty(t *testing.T) {
	env := testenv.New(t)
	projectID := initLocalWorkspace(t, env, "spoke-project")
	api := &propertyAPI{client: env.HTTP, urls: []string{env.URL}}
	cases := 0
	hegel.Test(t, func(ht *hegel.T) {
		cases++
		f := newRobustnessFixture(ht, api, projectID, cases)
		req := drawRobustnessRequest(ht, f)
		head := eventHead(api)
		status, body := api.doWithHeaders(env.URL, req.method, req.path, req.body, req.headers)
		label := fmt.Sprintf("%s %s headers=%v body=%s", req.method, req.path, req.headers, req.bodyText())
		if status >= 500 {
			panic(fmt.Sprintf("%s: answered %d: %s", label, status, body))
		}
		if status < 400 {
			return
		}
		if after := eventHead(api); after != head {
			panic(fmt.Sprintf("%s: refused with %d but the event feed moved %d -> %d: %s", label, status, head, after, body))
		}
		if req.registered && status != http.StatusMethodNotAllowed {
			var e struct {
				Error struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			if json.Unmarshal(body, &e) != nil || e.Error.Code == "" {
				panic(fmt.Sprintf("%s: refused with %d but no error code: %s", label, status, body))
			}
		}
	}, hegel.WithTestCases(700), hegel.WithDatabase(t.TempDir()))
}

type robustnessFixture struct {
	projectID              int64
	a, b                   issueIdentity
	commentUID             string
	linkID                 int64
	revision               int64
	contentRevision        int64
	otherProjectQualifier  string
	unknownULID, shortJunk string
}

type issueIdentity struct{ uid, shortID string }

func newRobustnessFixture(ht *hegel.T, api *propertyAPI, projectID int64, n int) robustnessFixture {
	f := robustnessFixture{projectID: projectID, unknownULID: "01ARZ3NDEKTSV4RRFFQ69G5FAV", shortJunk: "zzzz"}
	create := func(title string) issueIdentity {
		status, body := api.doPath(http.MethodPost, projectPath(projectID)+"/issues",
			map[string]any{"actor": "user-a", "title": title, "force_new": true}, "")
		var out struct {
			Issue struct {
				UID     string `json:"uid"`
				ShortID string `json:"short_id"`
			} `json:"issue"`
		}
		if status != http.StatusOK || json.Unmarshal(body, &out) != nil {
			panic(fmt.Sprintf("create: %d %s", status, body))
		}
		return issueIdentity{out.Issue.UID, out.Issue.ShortID}
	}
	f.a = create(fmt.Sprintf("Robustness case %d first issue", n))
	f.b = create(fmt.Sprintf("Robustness case %d second issue", n))
	status, body := api.doPath(http.MethodPost, issuePathRef(projectID, f.a.uid, "comments"),
		map[string]any{"actor": "user-a", "body": "A comment to edit."}, "")
	var comment struct {
		Comment struct {
			UID string `json:"uid"`
		} `json:"comment"`
	}
	if status != http.StatusOK || json.Unmarshal(body, &comment) != nil {
		panic(fmt.Sprintf("comment: %d %s", status, body))
	}
	f.commentUID = comment.Comment.UID
	status, body = api.doPath(http.MethodPost, issuePathRef(projectID, f.a.uid, "links"),
		map[string]any{"actor": "user-a", "type": "blocks", "to_ref": f.b.uid}, "")
	var link struct {
		Issue struct {
			Revision        int64 `json:"revision"`
			ContentRevision int64 `json:"content_revision"`
		} `json:"issue"`
		Link struct {
			ID int64 `json:"id"`
		} `json:"link"`
	}
	if status != http.StatusOK || json.Unmarshal(body, &link) != nil {
		panic(fmt.Sprintf("link: %d %s", status, body))
	}
	f.linkID, f.revision, f.contentRevision = link.Link.ID, link.Issue.Revision, link.Issue.ContentRevision
	return f
}

// eventHead returns the newest event ID in the global feed.
func eventHead(api *propertyAPI) int64 {
	var head int64
	for {
		status, body := api.doPath(http.MethodGet, fmt.Sprintf("/api/v1/events?after_id=%d&limit=1000", head), nil, "")
		var page struct {
			Events      []jsontext.Value `json:"events"`
			NextAfterID int64            `json:"next_after_id"`
		}
		if status != http.StatusOK || json.Unmarshal(body, &page) != nil {
			panic(fmt.Sprintf("poll events: %d %s", status, body))
		}
		if len(page.Events) == 0 {
			return head
		}
		head = page.NextAfterID
	}
}

type robustnessRequest struct {
	method     string
	path       string
	headers    map[string]string
	body       any // nil, a map, or raw []byte
	registered bool
}

func (r robustnessRequest) bodyText() string {
	switch b := r.body.(type) {
	case nil:
		return "<none>"
	case []byte:
		return strconv.Quote(string(b))
	default:
		encoded, _ := json.Marshal(b)
		return string(encoded)
	}
}

// robustnessRoute is a route and a plausible body for it. Paths use {ref},
// {comment}, {link}, {label}, and {project} placeholders.
type robustnessRoute struct {
	method string
	path   string
	body   func(f robustnessFixture) map[string]any
}

func actorOnly(robustnessFixture) map[string]any { return map[string]any{"actor": "user-a"} }

var robustnessRoutes = []robustnessRoute{
	{http.MethodGet, "/api/v1/projects/{project}/issues/{ref}", nil},
	{http.MethodPatch, "/api/v1/projects/{project}/issues/{ref}", func(f robustnessFixture) map[string]any {
		return map[string]any{"actor": "user-a", "title": "Renamed", "set_priority": 1,
			"expected_content_revision": f.contentRevision,
			"links_delta":               map[string]any{"add_related": []string{f.b.shortID}}}
	}},
	{http.MethodPost, "/api/v1/projects/{project}/issues/{ref}/actions/assign", func(robustnessFixture) map[string]any {
		return map[string]any{"actor": "user-a", "owner": "user-b"}
	}},
	{http.MethodPost, "/api/v1/projects/{project}/issues/{ref}/actions/claim", func(robustnessFixture) map[string]any {
		return map[string]any{"actor": "user-a", "ttl_seconds": 600}
	}},
	{http.MethodPost, "/api/v1/projects/{project}/issues/{ref}/actions/close", func(robustnessFixture) map[string]any {
		return map[string]any{"actor": "user-a", "reason": "done",
			"message":  "Finished the robustness case; the generated checks pass.",
			"evidence": []map[string]any{{"type": "test", "command": "make test"}}}
	}},
	{http.MethodPost, "/api/v1/projects/{project}/issues/{ref}/actions/reopen", actorOnly},
	{http.MethodPost, "/api/v1/projects/{project}/issues/{ref}/actions/unassign", actorOnly},
	{http.MethodPost, "/api/v1/projects/{project}/issues/{ref}/actions/priority", func(robustnessFixture) map[string]any {
		return map[string]any{"actor": "user-a", "priority": 2}
	}},
	{http.MethodPost, "/api/v1/projects/{project}/issues/{ref}/actions/delete", func(robustnessFixture) map[string]any {
		return map[string]any{"actor": "user-a", "confirm": "yes"}
	}},
	{http.MethodPost, "/api/v1/projects/{project}/issues/{ref}/actions/restore", actorOnly},
	{http.MethodPost, "/api/v1/projects/{project}/issues/{ref}/actions/move", func(robustnessFixture) map[string]any {
		return map[string]any{"actor": "user-a", "to_project": "spoke-project"}
	}},
	{http.MethodPost, "/api/v1/projects/{project}/issues/{ref}/comments", func(robustnessFixture) map[string]any {
		return map[string]any{"actor": "user-a", "body": "Another comment."}
	}},
	{http.MethodPatch, "/api/v1/projects/{project}/issues/{ref}/comments/{comment}", func(robustnessFixture) map[string]any {
		return map[string]any{"actor": "user-a", "body": "Edited comment."}
	}},
	{http.MethodGet, "/api/v1/projects/{project}/issues/{ref}/graph", nil},
	{http.MethodPost, "/api/v1/projects/{project}/issues/{ref}/labels", func(robustnessFixture) map[string]any {
		return map[string]any{"actor": "user-a", "label": "bug"}
	}},
	{http.MethodPatch, "/api/v1/projects/{project}/issues/{ref}/labels", func(robustnessFixture) map[string]any {
		return map[string]any{"actor": "user-a", "add": []string{"bug"}, "remove": []string{"docs"}}
	}},
	{http.MethodDelete, "/api/v1/projects/{project}/issues/{ref}/labels/{label}?actor=user-a", nil},
	{http.MethodPost, "/api/v1/projects/{project}/issues/{ref}/links", func(f robustnessFixture) map[string]any {
		return map[string]any{"actor": "user-a", "type": "parent", "to_ref": f.b.uid, "replace": true}
	}},
	{http.MethodDelete, "/api/v1/projects/{project}/issues/{ref}/links/{link}?actor=user-a", nil},
	{http.MethodPost, "/api/v1/projects/{project}/issues/{ref}/metadata", func(robustnessFixture) map[string]any {
		return map[string]any{"actor": "user-a", "patch": map[string]any{"work.attention": "stuck"}}
	}},
	{http.MethodPost, "/api/v1/projects/{project}/issues/{ref}/notifications", func(robustnessFixture) map[string]any {
		return map[string]any{"actor": "user-a", "to": "agent-a", "message": "Is this ready?"}
	}},
	{http.MethodPatch, "/api/v1/projects/{project}/issues/{ref}/planning-dates", func(robustnessFixture) map[string]any {
		return map[string]any{"actor": "user-a", "scheduled_on": "2026-12-08", "deadline_on": "2026-12-09"}
	}},
	{http.MethodGet, "/api/v1/projects/{project}/issues/{ref}/lease", nil},
	{http.MethodPost, "/api/v1/projects/{project}/issues/{ref}/lease/actions/acquire", func(robustnessFixture) map[string]any {
		return map[string]any{"actor": "user-a", "ttl_seconds": 600}
	}},
	{http.MethodPost, "/api/v1/projects/{project}/issues/{ref}/lease/actions/release", actorOnly},
	{http.MethodPost, "/api/v1/projects/{project}/issues", func(f robustnessFixture) map[string]any {
		return map[string]any{"actor": "user-a", "title": "Robustness created issue", "force_new": true,
			"priority": 3, "labels": []string{"docs"},
			"links": []map[string]any{{"type": "blocks", "to_ref": f.a.shortID, "incoming": true}}}
	}},
	{http.MethodGet, "/api/v1/projects/{project}/issues?sort=oldest", nil},
	{http.MethodGet, "/api/v1/projects/{project}/search?q=robustness", nil},
	{http.MethodGet, "/api/v1/projects/{project}/ready?sort=priority", nil},
	{http.MethodGet, "/api/v1/projects/{project}/events?after_id=0", nil},
	{http.MethodGet, "/api/v1/projects/{project}/events?issue={ref}", nil},
	{http.MethodPost, "/api/v1/projects/{project}/metadata", func(robustnessFixture) map[string]any {
		return map[string]any{"actor": "user-a", "patch": map[string]any{"owner.team": "docs"}}
	}},
	{http.MethodGet, "/api/v1/issues?sort=created", nil},
	{http.MethodGet, "/api/v1/ready", nil},
	{http.MethodGet, "/api/v1/events?after_id=0", nil},
}

func drawRobustnessRequest(ht *hegel.T, f robustnessFixture) robustnessRequest {
	// Reads take the most query parameters, so draw them more often.
	routes := robustnessRoutes
	if hegel.Draw(ht, hegel.WeightedBooleans(0.4)) {
		routes = slices.DeleteFunc(slices.Clone(routes), func(r robustnessRoute) bool { return r.method != http.MethodGet })
	}
	route := routes[hegel.Draw(ht, hegel.Integers(0, len(routes)-1))]
	req := robustnessRequest{method: route.method, registered: true, headers: map[string]string{}}
	if hegel.Draw(ht, hegel.WeightedBooleans(0.05)) {
		req.method = hegel.Draw(ht, hegel.SampledFrom([]string{
			http.MethodGet, http.MethodPost, http.MethodPatch, http.MethodPut, http.MethodDelete,
		}))
	}

	ref := hegel.Draw(ht, hegel.OneOf(
		hegel.Just(f.a.shortID), hegel.Just(f.a.uid), hegel.Just(strings.ToLower(f.a.uid)),
		hegel.Just("spoke-project#"+f.a.shortID), hegel.Just(f.b.shortID), hegel.Just(f.unknownULID),
		hegel.Just(f.shortJunk), hegel.Just("other-project#"+f.a.shortID), hegel.Just("#"+f.a.shortID),
		hegel.Just("0"), hegel.Just("-1"), hegel.Just(strings.Repeat("a", 300)),
		hegel.Text().MinSize(1).MaxSize(12),
	))
	project := strconv.FormatInt(f.projectID, 10)
	if hegel.Draw(ht, hegel.WeightedBooleans(0.1)) {
		project = hegel.Draw(ht, hegel.SampledFrom([]string{
			"0", "-1", "999999", "name:spoke-project", "name:", "name:missing-project", "abc", "9223372036854775808",
		}))
	}
	comment := f.commentUID
	if hegel.Draw(ht, hegel.WeightedBooleans(0.2)) {
		comment = hegel.Draw(ht, hegel.SampledFrom([]string{"1", f.unknownULID, f.commentUID[20:], "spoke-project#x"}))
	}
	link := strconv.FormatInt(f.linkID, 10)
	if hegel.Draw(ht, hegel.WeightedBooleans(0.2)) {
		link = hegel.Draw(ht, hegel.SampledFrom([]string{"0", "-5", "abc", "99999999999999999999"}))
	}
	label := hegel.Draw(ht, hegel.SampledFrom([]string{"bug", "BUG", "needs-review", "no such label", "a/b"}))
	path := route.path
	for placeholder, value := range map[string]string{
		"{project}": project, "{ref}": ref, "{comment}": comment, "{link}": link, "{label}": label,
	} {
		path = strings.ReplaceAll(path, placeholder, url.PathEscape(value))
	}
	if hegel.Draw(ht, hegel.WeightedBooleans(0.6)) {
		params := hegel.Draw(ht, hegel.Lists(hegel.SampledFrom([]string{
			"limit=-1", "limit=0", "limit=abc", "limit=99999999999999999999", "after_id=-3", "after_id=abc",
			"cursor=not-a-cursor", "cursor=", "sort=sideways", "sort=", "status=pending", "priority=7",
			"priority=none", "max_priority=-1", "owner=user-a", "unowned=maybe", "label=BAD%20LABEL",
			"meta==x", "meta=work.attention", "include_total=2", "compact=true", "project_ids=0",
			"project_id=-2", "actor=", "include_deleted=true", "mode=lexical", "q=",
		})).MaxSize(4))
		sep := "?"
		if strings.Contains(path, "?") {
			sep = "&"
		}
		if len(params) > 0 {
			path += sep + strings.Join(params, "&")
		}
	}
	req.path = path

	switch hegel.Draw(ht, hegel.Integers(0, 5)) {
	case 1:
		req.headers["If-Match"] = fmt.Sprintf(`"rev-%d"`, f.revision)
	case 2:
		req.headers["If-Match"] = hegel.Draw(ht, hegel.SampledFrom([]string{
			"", `"rev-0"`, "rev-1", `"rev--1"`, `"rev-99999999999999999999"`, "*", `W/"rev-1"`,
		}))
	case 3:
		req.headers["Idempotency-Key"] = hegel.Draw(ht, hegel.SampledFrom([]string{
			"retry-key", " ", strings.Repeat("k", 400),
		}))
	}

	if route.body == nil && !hegel.Draw(ht, hegel.WeightedBooleans(0.1)) {
		return req
	}
	if hegel.Draw(ht, hegel.WeightedBooleans(0.15)) {
		req.body = []byte(hegel.Draw(ht, hegel.SampledFrom([]string{
			"", "{", "null", "[]", `"text"`, "{}", `{"actor":`, "not json", `{"actor":"user-a",}`,
			`{"actor":"user-a","actor":"user-b"}`, "\x00", `{"title":"\ud800"}`,
		})))
		return req
	}
	body := map[string]any{"actor": "user-a"}
	if route.body != nil {
		body = route.body(f)
	}
	edits := hegel.Draw(ht, hegel.Integers(0, 3))
	for range edits {
		field := hegel.Draw(ht, hegel.SampledFrom(robustnessFields))
		switch hegel.Draw(ht, hegel.Integers(0, 2)) {
		case 0:
			delete(body, field)
		default:
			body[field] = hegel.Draw(ht, robustnessValue(f))
		}
	}
	req.body = body
	return req
}

var robustnessFields = []string{
	"actor", "title", "body", "owner", "priority", "set_priority", "clear_priority", "label", "labels",
	"add", "remove", "type", "to_ref", "replace", "patch", "reason", "message", "evidence", "to",
	"ttl_seconds", "force", "if_unowned", "links_delta", "links", "metadata", "scheduled_on",
	"deadline_on", "timezone", "kind", "reply_to", "teammate", "dry_run", "retry_protocol",
	"to_project", "expected_content_revision", "confirm", "force_new", "source",
}

func robustnessValue(f robustnessFixture) hegel.Generator[any] {
	return hegel.OneOf(
		hegel.Just[any](nil), hegel.Just[any](""), hegel.Just[any](true), hegel.Just[any](-1),
		hegel.Just[any](0), hegel.Just[any](5), hegel.Just[any](1e300), hegel.Just[any](int64(9007199254740993)),
		hegel.Just[any](f.a.uid), hegel.Just[any](f.b.shortID), hegel.Just[any]("user-b"),
		hegel.Just[any](strings.Repeat("x", 5000)), hegel.Just[any]([]any{}), hegel.Just[any]([]any{nil, 3}),
		hegel.Just[any]([]any{f.b.shortID, f.b.shortID}), hegel.Just[any]([]any{map[string]any{"type": "?"}}),
		hegel.Just[any](map[string]any{}), hegel.Just[any](map[string]any{"set_parent": f.a.uid}),
		hegel.Just[any](map[string]any{"add_blocks": []any{f.a.uid}, "remove_blocks": []any{f.a.shortID}}),
		hegel.Just[any](map[string]any{"work.attention": 7}), hegel.Just[any]("2026-02-30"),
		hegel.Just[any]("Local"), hegel.Just[any]("reply"),
		hegel.Map(hegel.Text().MaxSize(20), func(s string) any { return s }),
	)
}
