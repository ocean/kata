package daemon_test

import (
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"go.kenn.io/kata/internal/testenv"
	"hegel.dev/go/hegel"
)

// Relationships change through two routes: POST/DELETE .../links and the
// links_delta on PATCH .../issues/{ref}. This drives both, plus priority,
// owner, title, close and reopen, against a model of a handful of issues and
// checks after every step that each issue's read shows:
//
//   - exactly the parent, children, and blocks/related links the model holds,
//     on both endpoints of every link;
//   - the status, priority, owner, and title the model holds;
//   - revision moved by one on every issue a write changed the links or
//     state of (both link endpoints, and the old and new parent on a
//     replace), and nowhere else; content_revision moved by one on a title
//     change;
//   - a refused write (self link, parent cycle, parent already set,
//     parent_mismatch, stale If-Match, open children on close) changed
//     nothing;
//
// and that the project's ready queue holds exactly the open issues with no
// open blocker.
func TestIssueRelationshipRoutesMatchModelProperty(t *testing.T) {
	env := testenv.New(t)
	projectID := initLocalWorkspace(t, env, "spoke-project")
	runLinkGraphMachine(t, env.HTTP, projectID, env.URL)
}

// Shared mode: the same machine with each request sent to one of two
// daemons on one PostgreSQL database.
func TestIssueRelationshipRoutesMatchModelAcrossPostgresDaemonsProperty(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres testcontainer")
	}
	projectID, urls, _ := newPostgresDaemons(t, 2)
	runLinkGraphMachine(t, http.DefaultClient, projectID, urls...)
}

const linkGraphIssues = 4

func runLinkGraphMachine(t *testing.T, client *http.Client, projectID int64, urls ...string) {
	t.Helper()
	cases := 0
	hegel.Test(t, func(ht *hegel.T) {
		cases++
		m := &linkGraphMachine{
			propertyAPI: propertyAPI{client: client, urls: urls},
			projectID:   projectID,
			parent:      map[int]int{},
			edges:       map[linkEdge]bool{},
		}
		for i := range linkGraphIssues {
			m.createIssue(fmt.Sprintf("Relationship case %d issue %d", cases, i))
		}
		hegel.RunStateful(ht, m, hegel.WithStatefulStepCount(40))
	}, hegel.WithTestCases(50), hegel.WithDatabase(t.TempDir()))
}

// linkEdge is a blocks or related link between two model issues. blocks runs
// from a to b; related is symmetric and stored with a < b.
type linkEdge struct {
	kind string
	a, b int
}

func newEdge(kind string, a, b int) linkEdge {
	if kind == "related" && a > b {
		a, b = b, a
	}
	return linkEdge{kind, a, b}
}

type linkGraphIssue struct {
	uid, shortID    string
	title           string
	status          string
	priority        *int64
	owner           string
	revision        int64
	contentRevision int64
}

type linkGraphMachine struct {
	propertyAPI
	projectID int64
	issues    []linkGraphIssue
	parent    map[int]int // child -> parent
	edges     map[linkEdge]bool
	// feedCursor is the last project event the machine has read; every
	// event after it was written by this case's steps.
	feedCursor int64
	log        []string
}

func (m *linkGraphMachine) fail(tc hegel.TestCase, format string, args ...any) {
	for _, line := range m.log {
		tc.Note(line)
	}
	panic(failureWithSteps(m.log, format, args...))
}

func (m *linkGraphMachine) createIssue(title string) {
	status, body := m.doPath(http.MethodPost, projectPath(m.projectID)+"/issues",
		map[string]any{"actor": "user-a", "title": title, "force_new": true}, "")
	var out struct {
		Issue struct {
			UID      string `json:"uid"`
			ShortID  string `json:"short_id"`
			Revision int64  `json:"revision"`
		} `json:"issue"`
		Event struct {
			ID int64 `json:"id"`
		} `json:"event"`
	}
	if status != http.StatusOK || json.Unmarshal(body, &out) != nil || out.Issue.UID == "" {
		panic(fmt.Sprintf("create issue: %d %s", status, body))
	}
	m.feedCursor = out.Event.ID
	m.issues = append(m.issues, linkGraphIssue{
		uid: out.Issue.UID, shortID: out.Issue.ShortID, title: title, status: "open", revision: out.Issue.Revision,
	})
}

// ref names issue i the way a client might: short_id, qualified short_id,
// or ULID.
func (m *linkGraphMachine) ref(tc hegel.TestCase, i int) string {
	switch hegel.Draw(tc, hegel.Integers(0, 2)) {
	case 0:
		return m.issues[i].shortID
	case 1:
		return "spoke-project#" + m.issues[i].shortID
	default:
		return m.issues[i].uid
	}
}

func (m *linkGraphMachine) issuePath(i int, suffix string) string {
	return issuePathRef(m.projectID, m.issues[i].shortID, suffix)
}

// ifMatch draws no guard, the current revision, or a stale one.
func (m *linkGraphMachine) ifMatch(tc hegel.TestCase, i int) (string, bool) {
	current := m.issues[i].revision
	switch hegel.Draw(tc, hegel.Integers(0, 2)) {
	case 0:
		return "", false
	case 1:
		return fmt.Sprintf(`"rev-%d"`, current), false
	default:
		back := hegel.Draw(tc, hegel.Integers[int64](1, 3))
		return fmt.Sprintf(`"rev-%d"`, max(current-back, 0)), true
	}
}

// wouldCycle reports whether making p the parent of c closes a loop.
func (m *linkGraphMachine) wouldCycle(c, p int) bool {
	for cursor := p; ; {
		if cursor == c {
			return true
		}
		next, ok := m.parent[cursor]
		if !ok {
			return false
		}
		cursor = next
	}
}

func (m *linkGraphMachine) hasOpenChildren(i int) bool {
	for child, parent := range m.parent {
		if parent == i && m.issues[child].status == "open" {
			return true
		}
	}
	return false
}

// outcome is what the model expects from one write.
type outcome struct {
	refused bool             // the daemon must answer 4xx and change nothing
	codes   []int            // acceptable refusal statuses; empty means any 4xx
	touched map[int]struct{} // issues whose revision moves by one
}

func refusedWith(codes ...int) outcome { return outcome{refused: true, codes: codes} }

// expect checks the answer against the outcome and, when accepted, applies
// apply to the model first so the invariant can compare reads with it.
func (m *linkGraphMachine) expect(tc hegel.TestCase, label string, status int, body []byte, want outcome, apply func()) {
	m.log = append(m.log, fmt.Sprintf("%s -> %d", label, status))
	m.checkFeed(tc, label, status, body, want)
	if want.refused {
		if status < 400 || status >= 500 || (len(want.codes) > 0 && !slices.Contains(want.codes, status)) {
			m.fail(tc, "%s: answered %d, want refusal %v: %s", label, status, want.codes, body)
		}
		return
	}
	if status != http.StatusOK {
		m.fail(tc, "%s: answered %d, want 200: %s", label, status, body)
	}
	if apply != nil {
		apply()
	}
	for i := range want.touched {
		m.issues[i].revision++
	}
}

// checkFeed reads the project's event feed past the last event seen, in
// pages of a drawn size, and checks that the pages are in strictly rising
// order with no repeats and a cursor that names the last event. A refused
// write and a write that answers changed:false must add no event; a write
// that changed something must add the events its response names and at
// least one event naming every issue whose revision it moved.
func (m *linkGraphMachine) checkFeed(tc hegel.TestCase, label string, status int, body []byte, want outcome) {
	limit := hegel.Draw(tc, hegel.Integers(1, 3))
	var fresh []feedEvent
	for {
		m.route(tc)
		path := fmt.Sprintf("%s/events?after_id=%d&limit=%d", projectPath(m.projectID), m.feedCursor, limit)
		code, raw := m.doPath(http.MethodGet, path, nil, "")
		var page struct {
			ResetRequired bool        `json:"reset_required"`
			Events        []feedEvent `json:"events"`
			NextAfterID   int64       `json:"next_after_id"`
		}
		if code != http.StatusOK || json.Unmarshal(raw, &page) != nil || page.ResetRequired {
			m.fail(tc, "%s: poll events after %d: %d %s", label, m.feedCursor, code, raw)
		}
		if len(page.Events) > limit {
			m.fail(tc, "%s: poll with limit %d returned %d events", label, limit, len(page.Events))
		}
		if len(page.Events) == 0 {
			if page.NextAfterID != m.feedCursor {
				m.fail(tc, "%s: empty page after %d says next_after_id %d", label, m.feedCursor, page.NextAfterID)
			}
			break
		}
		for _, e := range page.Events {
			if e.EventID <= m.feedCursor {
				m.fail(tc, "%s: poll after %d returned event %d", label, m.feedCursor, e.EventID)
			}
			m.feedCursor = e.EventID
			fresh = append(fresh, e)
		}
		if page.NextAfterID != m.feedCursor {
			m.fail(tc, "%s: page ending at event %d says next_after_id %d", label, m.feedCursor, page.NextAfterID)
		}
	}
	var types []string
	ids := map[int64]bool{}
	for _, e := range fresh {
		types = append(types, e.Type)
		ids[e.EventID] = true
	}
	// An event names an issue as its subject, its related issue, or, for
	// a batched issue.links_changed, a peer in its payload.
	names := func(i int) bool {
		uid := m.issues[i].uid
		for _, e := range fresh {
			if (e.IssueUID != nil && *e.IssueUID == uid) || (e.RelatedIssueUID != nil && *e.RelatedIssueUID == uid) ||
				strings.Contains(string(e.Payload), `"`+uid+`"`) {
				return true
			}
		}
		return false
	}
	var resp struct {
		Changed bool `json:"changed"`
		Event   *struct {
			ID int64 `json:"id"`
		} `json:"event"`
		Events []struct {
			ID int64 `json:"id"`
		} `json:"events"`
	}
	_ = json.Unmarshal(body, &resp)
	switch {
	case want.refused && len(fresh) > 0:
		m.fail(tc, "%s: refused with %d but added events %v", label, status, types)
	case !want.refused && !resp.Changed && len(fresh) > 0:
		m.fail(tc, "%s: answered changed:false but added events %v", label, types)
	case !want.refused && resp.Changed && len(fresh) == 0:
		m.fail(tc, "%s: answered changed:true but added no event", label)
	}
	if resp.Event != nil && !ids[resp.Event.ID] {
		m.fail(tc, "%s: response event %d is not among the new feed events %v", label, resp.Event.ID, fresh)
	}
	for _, e := range resp.Events {
		if !ids[e.ID] {
			m.fail(tc, "%s: response event %d is not among the new feed events %v", label, e.ID, fresh)
		}
	}
	for i := range want.touched {
		if !names(i) {
			m.fail(tc, "%s: moved issue %d's revision but no new event names it: %v", label, i, types)
		}
	}
}

type feedEvent struct {
	EventID         int64          `json:"event_id"`
	Type            string         `json:"type"`
	IssueUID        *string        `json:"issue_uid"`
	RelatedIssueUID *string        `json:"related_issue_uid"`
	Payload         jsontext.Value `json:"payload"`
}

func touched(ids ...int) map[int]struct{} {
	out := map[int]struct{}{}
	for _, id := range ids {
		out[id] = struct{}{}
	}
	return out
}

func (m *linkGraphMachine) drawPair(tc hegel.TestCase) (int, int) {
	from := hegel.Draw(tc, hegel.Integers(0, len(m.issues)-1))
	// Self links are drawn about one time in eight.
	if hegel.Draw(tc, hegel.WeightedBooleans(0.125)) {
		return from, from
	}
	to := hegel.Draw(tc, hegel.Integers(0, len(m.issues)-2))
	if to >= from {
		to++
	}
	return from, to
}

func (m *linkGraphMachine) RuleLinkWithPost(tc hegel.TestCase) {
	kind := hegel.Draw(tc, hegel.SampledFrom([]string{"parent", "blocks", "related"}))
	from, to := m.drawPair(tc)
	replace := kind == "parent" && hegel.Draw(tc, hegel.Booleans())
	header, stale := m.ifMatch(tc, from)
	body := map[string]any{"actor": "user-a", "type": kind, "to_ref": m.ref(tc, to)}
	if replace {
		body["replace"] = true
	}
	m.route(tc)
	status, resp := m.doPath(http.MethodPost, m.issuePath(from, "links"), body, header)
	label := fmt.Sprintf("POST link %d %s %d replace=%v if-match=%s", from, kind, to, replace, header)

	var want outcome
	var apply func()
	current, hasParent := m.parent[from]
	switch {
	case from == to:
		want = refusedWith(http.StatusBadRequest)
	case stale:
		want = refusedWith(http.StatusPreconditionFailed)
	case kind == "parent" && hasParent && current == to:
		want = outcome{}
	case kind == "parent" && hasParent && !replace && m.wouldCycle(from, to):
		// Both refusals apply. SQLite checks the cycle first (400) and
		// PostgreSQL the existing parent first (409); no contract orders them.
		want = refusedWith(http.StatusBadRequest, http.StatusConflict)
	case kind == "parent" && m.wouldCycle(from, to):
		want = refusedWith(http.StatusBadRequest)
	case kind == "parent" && hasParent && !replace:
		want = refusedWith(http.StatusConflict)
	case kind == "parent" && hasParent:
		want = outcome{touched: touched(from, current, to)}
		apply = func() { m.parent[from] = to }
	case kind == "parent":
		want = outcome{touched: touched(from, to)}
		apply = func() { m.parent[from] = to }
	case m.edges[newEdge(kind, from, to)]:
		want = outcome{}
	default:
		want = outcome{touched: touched(from, to)}
		apply = func() { m.edges[newEdge(kind, from, to)] = true }
	}
	m.expect(tc, label, status, resp, want, apply)
	m.checkReturnedRevision(tc, label, from, status, resp)
}

// RuleUnlinkWithDelete deletes a link through one of its endpoints, through
// an issue that is not an endpoint (404 link_not_found), or deletes a link
// ID that does not exist (an idempotent no-op).
func (m *linkGraphMachine) RuleUnlinkWithDelete(tc hegel.TestCase) {
	type held struct {
		kind string
		a, b int
	}
	var links []held
	for c, p := range m.parent {
		links = append(links, held{"parent", c, p})
	}
	for e := range m.edges {
		links = append(links, held{e.kind, e.a, e.b})
	}
	slices.SortFunc(links, func(x, y held) int {
		return cmp.Or(strings.Compare(x.kind, y.kind), cmp.Compare(x.a, y.a), cmp.Compare(x.b, y.b))
	})
	var linkID int64
	var via int
	var want outcome
	var apply func()
	header := ""
	stale := false
	label := ""
	if len(links) == 0 || hegel.Draw(tc, hegel.WeightedBooleans(0.1)) {
		via = hegel.Draw(tc, hegel.Integers(0, len(m.issues)-1))
		linkID = 1 << 40
		header, stale = m.ifMatch(tc, via)
		label = fmt.Sprintf("DELETE missing link via %d if-match=%s", via, header)
		if stale {
			want = refusedWith(http.StatusPreconditionFailed)
		}
	} else {
		pick := links[hegel.Draw(tc, hegel.Integers(0, len(links)-1))]
		linkID = m.linkID(tc, pick.kind, pick.a, pick.b)
		via = hegel.Draw(tc, hegel.Integers(0, len(m.issues)-1))
		header, stale = m.ifMatch(tc, via)
		label = fmt.Sprintf("DELETE %s link %d-%d via %d if-match=%s", pick.kind, pick.a, pick.b, via, header)
		switch {
		case stale:
			want = refusedWith(http.StatusPreconditionFailed)
		case via != pick.a && via != pick.b:
			want = refusedWith(http.StatusNotFound)
		default:
			want = outcome{touched: touched(pick.a, pick.b)}
			apply = func() {
				if pick.kind == "parent" {
					delete(m.parent, pick.a)
				} else {
					delete(m.edges, linkEdge{pick.kind, pick.a, pick.b})
				}
			}
		}
	}
	m.route(tc)
	status, resp := m.doPath(http.MethodDelete,
		m.issuePath(via, "links/"+strconv.FormatInt(linkID, 10)+"?actor=user-a"), nil, header)
	m.expect(tc, label, status, resp, want, apply)
	m.checkReturnedRevision(tc, label, via, status, resp)
}

// RulePatchLinksDelta sends one or two relationship operations in one PATCH.
func (m *linkGraphMachine) RulePatchLinksDelta(tc hegel.TestCase) {
	from := hegel.Draw(tc, hegel.Integers(0, len(m.issues)-1))
	ops := hegel.Draw(tc, hegel.Lists(hegel.SampledFrom([]string{
		"set_parent", "remove_parent", "add_blocks", "add_blocked_by", "add_related",
		"remove_blocks", "remove_blocked_by", "remove_related",
	})).MinSize(1).MaxSize(2))
	delta := map[string]any{}
	var steps []string
	type op struct {
		name   string
		target int
	}
	var planned []op
	for _, name := range ops {
		target := hegel.Draw(tc, hegel.Integers(0, len(m.issues)-1))
		ref := m.ref(tc, target)
		if name == "set_parent" || name == "remove_parent" {
			if _, dup := delta["set_parent"]; dup {
				continue
			}
			if _, dup := delta["remove_parent"]; dup {
				continue
			}
			delta[name] = ref
		} else {
			list, _ := delta[name].([]string)
			delta[name] = append(list, ref)
		}
		planned = append(planned, op{name, target})
		steps = append(steps, fmt.Sprintf("%s %d", name, target))
	}
	header, stale := m.ifMatch(tc, from)
	label := fmt.Sprintf("PATCH %d links_delta %v if-match=%s", from, steps, header)

	// Play the operations on a copy of the model; the first invalid one
	// refuses the whole request.
	parent := maps.Clone(m.parent)
	edges := maps.Clone(m.edges)
	changed := map[int]struct{}{}
	var want outcome
	conflict := func(add, remove string) bool {
		for _, a := range planned {
			for _, r := range planned {
				if a.name == add && r.name == remove && a.target == r.target {
					return true
				}
			}
		}
		return false
	}
	switch {
	case conflict("add_blocks", "remove_blocks"), conflict("add_blocked_by", "remove_blocked_by"),
		conflict("add_related", "remove_related"):
		want = refusedWith(http.StatusBadRequest)
	}
	for _, o := range planned {
		if want.refused {
			break
		}
		t := o.target
		switch o.name {
		case "set_parent":
			current, has := parent[from]
			switch {
			case t == from:
				want = refusedWith(http.StatusBadRequest)
			case has && current == t:
			case m.wouldCycleIn(parent, from, t):
				want = refusedWith(http.StatusBadRequest)
			default:
				if has {
					changed[current] = struct{}{}
				}
				parent[from] = t
				changed[from], changed[t] = struct{}{}, struct{}{}
			}
		case "remove_parent":
			current, has := parent[from]
			if !has || current != t {
				want = refusedWith(http.StatusConflict, http.StatusBadRequest)
				break
			}
			delete(parent, from)
			changed[from], changed[t] = struct{}{}, struct{}{}
		case "add_blocks", "add_blocked_by", "add_related":
			if t == from {
				want = refusedWith(http.StatusBadRequest)
				break
			}
			e := map[string]linkEdge{
				"add_blocks": newEdge("blocks", from, t), "add_blocked_by": newEdge("blocks", t, from),
				"add_related": newEdge("related", from, t),
			}[o.name]
			if !edges[e] {
				edges[e] = true
				changed[from], changed[t] = struct{}{}, struct{}{}
			}
		default:
			e := map[string]linkEdge{
				"remove_blocks": newEdge("blocks", from, t), "remove_blocked_by": newEdge("blocks", t, from),
				"remove_related": newEdge("related", from, t),
			}[o.name]
			if edges[e] {
				delete(edges, e)
				changed[from], changed[t] = struct{}{}, struct{}{}
			}
		}
	}
	if !want.refused && stale {
		want = refusedWith(http.StatusPreconditionFailed)
	}
	if want.refused && (stale || len(planned) > 1) {
		// With more than one reason to refuse, whichever check runs first
		// may answer; any refusal must still change nothing.
		want.codes = nil
	}
	var apply func()
	if !want.refused {
		want.touched = changed
		apply = func() { m.parent, m.edges = parent, edges }
	}
	m.route(tc)
	status, resp := m.doPath(http.MethodPatch, m.issuePath(from, ""),
		map[string]any{"actor": "user-a", "links_delta": delta}, header)
	m.expect(tc, label, status, resp, want, apply)
	m.checkReturnedRevision(tc, label, from, status, resp)
}

func (m *linkGraphMachine) wouldCycleIn(parent map[int]int, c, p int) bool {
	saved := m.parent
	m.parent = parent
	defer func() { m.parent = saved }()
	return m.wouldCycle(c, p)
}

// RuleEditFields changes priority, owner, or title through PATCH, guarded
// by a drawn If-Match and expected_content_revision.
func (m *linkGraphMachine) RuleEditFields(tc hegel.TestCase) {
	i := hegel.Draw(tc, hegel.Integers(0, len(m.issues)-1))
	issue := m.issues[i]
	body := map[string]any{"actor": "user-a"}
	var label string
	var apply func()
	stateChanged, contentChanged := false, false
	switch hegel.Draw(tc, hegel.Integers(0, 3)) {
	case 0:
		p := hegel.Draw(tc, hegel.Integers[int64](0, 4))
		body["set_priority"] = p
		label = fmt.Sprintf("set priority %d", p)
		stateChanged = issue.priority == nil || *issue.priority != p
		apply = func() { m.issues[i].priority = &p }
	case 1:
		body["clear_priority"] = true
		label = "clear priority"
		stateChanged = issue.priority != nil
		apply = func() { m.issues[i].priority = nil }
	case 2:
		owner := hegel.Draw(tc, hegel.SampledFrom([]string{"user-a", "user-b"}))
		body["owner"] = owner
		label = "set owner " + owner
		stateChanged = issue.owner != owner
		apply = func() { m.issues[i].owner = owner }
	default:
		title := hegel.Draw(tc, hegel.SampledFrom([]string{issue.title, issue.title + " (edited)"}))
		body["title"] = title
		label = fmt.Sprintf("set title %q", title)
		contentChanged = title != issue.title
		apply = func() { m.issues[i].title = title }
	}
	header, stale := m.ifMatch(tc, i)
	staleContent := false
	if hegel.Draw(tc, hegel.Booleans()) {
		expected := issue.contentRevision
		if hegel.Draw(tc, hegel.WeightedBooleans(0.3)) {
			expected++
			staleContent = true
		}
		body["expected_content_revision"] = expected
		label += fmt.Sprintf(" expected_content_revision=%d", expected)
	}
	label = fmt.Sprintf("PATCH %d %s if-match=%s", i, label, header)
	want := outcome{}
	if stale || staleContent {
		want = refusedWith(http.StatusPreconditionFailed)
	} else if stateChanged {
		want.touched = touched(i)
	}
	if contentChanged && !want.refused {
		inner := apply
		apply = func() { inner(); m.issues[i].contentRevision++ }
	}
	m.route(tc)
	status, resp := m.doPath(http.MethodPatch, m.issuePath(i, ""), body, header)
	m.expect(tc, label, status, resp, want, apply)
	m.checkReturnedRevision(tc, label, i, status, resp)
}

func (m *linkGraphMachine) RuleClose(tc hegel.TestCase) {
	i := hegel.Draw(tc, hegel.Integers(0, len(m.issues)-1))
	header, stale := m.ifMatch(tc, i)
	body := map[string]any{
		"actor": "user-a", "reason": "done",
		"message":  "Finished the relationship case; the generated checks pass.",
		"evidence": []map[string]any{{"type": "test", "command": "make test"}},
	}
	if header != "" {
		body["retry_protocol"] = "close-v1"
	}
	label := fmt.Sprintf("close %d if-match=%s", i, header)
	var want outcome
	var apply func()
	switch {
	case stale:
		want = refusedWith(http.StatusPreconditionFailed)
	case m.issues[i].status == "closed":
	case m.hasOpenChildren(i):
		want = refusedWith(http.StatusConflict)
	default:
		want = outcome{touched: touched(i)}
		apply = func() { m.issues[i].status = "closed" }
	}
	m.route(tc)
	status, resp := m.doPath(http.MethodPost, m.issuePath(i, "actions/close"), body, header)
	m.expect(tc, label, status, resp, want, apply)
	m.checkReturnedRevision(tc, label, i, status, resp)
}

func (m *linkGraphMachine) RuleReopen(tc hegel.TestCase) {
	i := hegel.Draw(tc, hegel.Integers(0, len(m.issues)-1))
	header, stale := m.ifMatch(tc, i)
	label := fmt.Sprintf("reopen %d if-match=%s", i, header)
	var want outcome
	var apply func()
	switch {
	case stale:
		want = refusedWith(http.StatusPreconditionFailed)
	case m.issues[i].status == "open":
	default:
		want = outcome{touched: touched(i)}
		apply = func() { m.issues[i].status = "open" }
	}
	m.route(tc)
	status, resp := m.doPath(http.MethodPost, m.issuePath(i, "actions/reopen"), map[string]any{"actor": "user-a"}, header)
	m.expect(tc, label, status, resp, want, apply)
	m.checkReturnedRevision(tc, label, i, status, resp)
}

func (m *linkGraphMachine) checkReturnedRevision(tc hegel.TestCase, label string, i int, status int, body []byte) {
	if status != http.StatusOK {
		return
	}
	if returned, ok := returnedRevision(body); ok && returned != m.issues[i].revision {
		m.fail(tc, "%s: response says revision %d, the model holds %d: %s", label, returned, m.issues[i].revision, body)
	}
}

// linkID finds a held link's ID from a read of its first endpoint.
func (m *linkGraphMachine) linkID(tc hegel.TestCase, kind string, a, b int) int64 {
	view := m.show(tc, a)
	for _, link := range view.Links {
		if link.Type == kind && m.indexOf(link.From.UID) == a && m.indexOf(link.To.UID) == b {
			return link.ID
		}
	}
	m.fail(tc, "issue %d's read has no %s link to %d: %+v", a, kind, b, view.Links)
	return 0
}

func (m *linkGraphMachine) indexOf(uid string) int {
	for i, issue := range m.issues {
		if issue.uid == uid {
			return i
		}
	}
	return -1
}

type linkGraphView struct {
	Issue struct {
		UID             string  `json:"uid"`
		Title           string  `json:"title"`
		Status          string  `json:"status"`
		Priority        *int64  `json:"priority"`
		Owner           *string `json:"owner"`
		Revision        int64   `json:"revision"`
		ContentRevision int64   `json:"content_revision"`
	} `json:"issue"`
	Links []struct {
		ID   int64  `json:"id"`
		Type string `json:"type"`
		From struct {
			UID string `json:"uid"`
		} `json:"from"`
		To struct {
			UID string `json:"uid"`
		} `json:"to"`
	} `json:"links"`
	Parent *struct {
		UID string `json:"uid"`
	} `json:"parent"`
	Children []struct {
		UID string `json:"uid"`
	} `json:"children"`
}

func (m *linkGraphMachine) show(tc hegel.TestCase, i int) linkGraphView {
	m.route(tc)
	status, body := m.doPath(http.MethodGet, m.issuePath(i, ""), nil, "")
	if status != http.StatusOK {
		m.fail(tc, "read issue %d: %d %s", i, status, body)
	}
	var view linkGraphView
	if err := json.Unmarshal(body, &view); err != nil {
		m.fail(tc, "decode issue %d: %v: %s", i, err, body)
	}
	return view
}

func (m *linkGraphMachine) InvariantReadsMatchModel(tc hegel.TestCase) {
	for i, want := range m.issues {
		view := m.show(tc, i)
		got := view.Issue
		owner := ""
		if got.Owner != nil {
			owner = *got.Owner
		}
		if got.Status != want.status || owner != want.owner || got.Title != want.title ||
			!priorityEqualProperty(got.Priority, want.priority) {
			m.fail(tc, "issue %d reads status=%s owner=%q title=%q priority=%v, model holds %+v",
				i, got.Status, owner, got.Title, got.Priority, want)
		}
		if got.Revision != want.revision || got.ContentRevision != want.contentRevision {
			m.fail(tc, "issue %d reads revision %d content_revision %d, model holds %d and %d",
				i, got.Revision, got.ContentRevision, want.revision, want.contentRevision)
		}
		wantParent := -1
		if p, ok := m.parent[i]; ok {
			wantParent = p
		}
		gotParent := -1
		if view.Parent != nil {
			gotParent = m.indexOf(view.Parent.UID)
		}
		if gotParent != wantParent {
			m.fail(tc, "issue %d reads parent %d, model holds %d", i, gotParent, wantParent)
		}
		var wantChildren, gotChildren []int
		for c, p := range m.parent {
			if p == i {
				wantChildren = append(wantChildren, c)
			}
		}
		for _, c := range view.Children {
			gotChildren = append(gotChildren, m.indexOf(c.UID))
		}
		slices.Sort(wantChildren)
		slices.Sort(gotChildren)
		if !slices.Equal(gotChildren, wantChildren) {
			m.fail(tc, "issue %d reads children %v, model holds %v", i, gotChildren, wantChildren)
		}
		var wantLinks, gotLinks []string
		for c, p := range m.parent {
			if c == i || p == i {
				wantLinks = append(wantLinks, fmt.Sprintf("parent %d->%d", c, p))
			}
		}
		for e := range m.edges {
			if e.a == i || e.b == i {
				wantLinks = append(wantLinks, fmt.Sprintf("%s %d->%d", e.kind, e.a, e.b))
			}
		}
		for _, link := range view.Links {
			a, b := m.indexOf(link.From.UID), m.indexOf(link.To.UID)
			gotLinks = append(gotLinks, fmt.Sprintf("%s %d->%d", link.Type, a, b))
		}
		slices.Sort(wantLinks)
		slices.Sort(gotLinks)
		if !slices.Equal(gotLinks, wantLinks) {
			m.fail(tc, "issue %d reads links %v, model holds %v", i, gotLinks, wantLinks)
		}
	}
	m.checkReady(tc)
}

// checkReady compares the ready queue, narrowed to this case's issues, with
// the open issues that no open issue blocks.
func (m *linkGraphMachine) checkReady(tc hegel.TestCase) {
	m.route(tc)
	status, body := m.doPath(http.MethodGet, projectPath(m.projectID)+"/ready", nil, "")
	if status != http.StatusOK {
		m.fail(tc, "ready: %d %s", status, body)
	}
	var out struct {
		Issues []struct {
			UID string `json:"uid"`
		} `json:"issues"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		m.fail(tc, "decode ready: %v: %s", err, body)
	}
	var got []int
	for _, issue := range out.Issues {
		if i := m.indexOf(issue.UID); i >= 0 {
			got = append(got, i)
		}
	}
	var want []int
	for i, issue := range m.issues {
		if issue.status != "open" {
			continue
		}
		blocked := false
		for e := range m.edges {
			if e.kind == "blocks" && e.b == i && m.issues[e.a].status == "open" {
				blocked = true
			}
		}
		if !blocked {
			want = append(want, i)
		}
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		m.fail(tc, "ready holds %v, model expects %v", got, want)
	}
}

func priorityEqualProperty(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}
