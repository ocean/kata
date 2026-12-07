package daemon_test

import (
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv"
	"hegel.dev/go/hegel"
)

// Idempotency-Key makes create, comment, and close safe to retry
// (docs/reference/cli.md and docs/reference/http-api.md, Comment Endpoints):
//
//   - create: reusing a key in a project with the same request fields
//     returns the original issue; changed fields return 409
//     idempotency_mismatch naming the original issue;
//   - comment: keys belong to one issue; the same actor and body return the
//     original comment, whatever ref form names the issue; a changed actor
//     or body returns a conflict;
//   - close: an exact retry returns the original issue.closed event as
//     original_event without closing again, even after a reopen; reusing the
//     key with a different issue or message returns a conflict.
//
// This drives keyed and unkeyed writes over two projects against a model and
// checks every answer, that a replay or a conflict writes no event, that a
// fresh write writes one, and that issue counts, statuses, and comment
// counts match the model after every step.
func TestIdempotentWritesMatchModelProperty(t *testing.T) {
	env := testenv.New(t)
	initLocalWorkspace(t, env, "example-workspace")
	ctx := t.Context()
	projects := 0
	newProject := func() int64 {
		projects++
		project, err := env.DB.CreateProject(ctx, fmt.Sprintf("idempotency-project-%d", projects))
		if err != nil {
			panic(err)
		}
		return project.ID
	}
	runIdempotencyMachine(t, env.HTTP, newProject, env.URL)
}

// Shared mode: two daemons on one PostgreSQL database, so a retry can reach
// a different daemon than the original request.
func TestIdempotentWritesMatchModelAcrossPostgresDaemonsProperty(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres testcontainer")
	}
	_, urls, dsn := newPostgresDaemons(t, 2)
	ctx := t.Context()
	store, err := pgstore.Open(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	projects := 0
	newProject := func() int64 {
		projects++
		project, err := store.CreateProject(ctx, fmt.Sprintf("idempotency-project-%d", projects))
		if err != nil {
			panic(err)
		}
		return project.ID
	}
	runIdempotencyMachine(t, http.DefaultClient, newProject, urls...)
}

func runIdempotencyMachine(t *testing.T, client *http.Client, newProject func() int64, urls ...string) {
	t.Helper()
	hegel.Test(t, func(ht *hegel.T) {
		m := &idempotencyMachine{
			propertyAPI: propertyAPI{client: client, urls: urls},
			projects:    []int64{newProject(), newProject()},
			cursors:     make([]int64, 2),
			counts:      make([]int, 2),
			creates:     map[projectKey]createReceipt{},
			closes:      map[projectKey]closeReceipt{},
			comments:    map[issueKey]commentReceipt{},
		}
		for p := range m.projects {
			m.cursors[p] = m.feedHead(p)
		}
		hegel.RunStateful(ht, m, hegel.WithStatefulStepCount(30))
	}, hegel.WithTestCases(40), hegel.WithDatabase(t.TempDir()))
}

var idempotencyKeys = []string{"", "retry-key-a", "retry-key-b"}

type projectKey struct {
	project int
	key     string
}

type issueKey struct {
	issue string
	key   string
}

type createReceipt struct {
	request createRequest
	uid     string
}

type closeReceipt struct {
	issue    int
	message  string
	eventUID string
}

type commentReceipt struct {
	actor, body, commentUID string
}

type idempotencyIssue struct {
	uid, shortID string
	project      int
	status       string
	comments     int
}

type idempotencyMachine struct {
	propertyAPI
	projects []int64
	cursors  []int64 // last event read in each project's feed
	counts   []int   // issues per project
	issues   []*idempotencyIssue
	creates  map[projectKey]createReceipt
	closes   map[projectKey]closeReceipt
	comments map[issueKey]commentReceipt
	log      []string
}

func (m *idempotencyMachine) fail(tc hegel.TestCase, format string, args ...any) {
	for _, line := range m.log {
		tc.Note(line)
	}
	panic(failureWithSteps(m.log, format, args...))
}

func (m *idempotencyMachine) send(tc hegel.TestCase, method, path, key string, body any) (int, []byte) {
	m.route(tc)
	var headers map[string]string
	if key != "" {
		headers = map[string]string{"Idempotency-Key": key}
	}
	return m.doWithHeaders(m.urls[m.current], method, path, body, headers)
}

// feedHead returns the last event in project p's feed.
func (m *idempotencyMachine) feedHead(p int) int64 {
	var head int64
	for {
		events := m.pollEvents(p, head)
		if len(events) == 0 {
			return head
		}
		head = events[len(events)-1].EventID
	}
}

func (m *idempotencyMachine) pollEvents(p int, after int64) []feedEvent {
	path := fmt.Sprintf("%s/events?after_id=%d&limit=1000", projectPath(m.projects[p]), after)
	status, body := m.doPath(http.MethodGet, path, nil, "")
	var page struct {
		Events []feedEvent `json:"events"`
	}
	if status != http.StatusOK || json.Unmarshal(body, &page) != nil {
		panic(fmt.Sprintf("poll events: %d %s", status, body))
	}
	return page.Events
}

// newEvents reads and consumes the events written to project p since the
// last read.
func (m *idempotencyMachine) newEvents(p int) []string {
	var types []string
	for {
		events := m.pollEvents(p, m.cursors[p])
		if len(events) == 0 {
			return types
		}
		for _, e := range events {
			types = append(types, e.Type)
		}
		m.cursors[p] = events[len(events)-1].EventID
	}
}

// expectEvents checks whether a step wrote events to project p.
func (m *idempotencyMachine) expectEvents(tc hegel.TestCase, label string, p int, wrote bool) {
	types := m.newEvents(p)
	if wrote && len(types) == 0 {
		m.fail(tc, "%s: wrote nothing to the feed", label)
	}
	if !wrote && len(types) > 0 {
		m.fail(tc, "%s: should write nothing, but the feed gained %v", label, types)
	}
}

type errorBody struct {
	Error struct {
		Code string         `json:"code"`
		Data map[string]any `json:"data"`
	} `json:"error"`
}

// createRequest is one create's request fields.
type createRequest struct {
	title, text, priority, owner string
	labels                       []string
}

// fields is what identifies the create: labels are a set, so their order
// does not count.
func (r createRequest) fields() string {
	return fmt.Sprintf("%q|%q|%s|%s|%v", r.title, r.text, r.priority, r.owner, slices.Sorted(slices.Values(r.labels)))
}

func (r createRequest) body() map[string]any {
	body := map[string]any{"actor": "user-a", "title": r.title, "force_new": true}
	if r.text != "" {
		body["body"] = r.text
	}
	if r.priority != "" {
		body["priority"] = int64(r.priority[0] - '0')
	}
	if r.owner != "" {
		body["owner"] = r.owner
	}
	if len(r.labels) > 0 {
		body["labels"] = r.labels
	}
	return body
}

var (
	createTitles     = []string{"Retry the export", "Retry the import"}
	createTexts      = []string{"", "Steps are in the log."}
	createPriorities = []string{"", "1", "2"}
	createOwners     = []string{"", "user-b"}
)

func (m *idempotencyMachine) RuleCreate(tc hegel.TestCase) {
	p := hegel.Draw(tc, hegel.Integers(0, 1))
	key := hegel.Draw(tc, hegel.SampledFrom(idempotencyKeys))
	m.create(tc, p, key, createRequest{
		title:    hegel.Draw(tc, hegel.SampledFrom(createTitles)),
		text:     hegel.Draw(tc, hegel.SampledFrom(createTexts)),
		priority: hegel.Draw(tc, hegel.SampledFrom(createPriorities)),
		owner:    hegel.Draw(tc, hegel.SampledFrom(createOwners)),
		labels:   hegel.Draw(tc, hegel.UniqueLists(hegel.SampledFrom([]string{"bug", "docs"})).MaxSize(2)),
	})
}

// RuleRetryCreate resends a keyed create, with its labels in another order
// and, sometimes, one field changed. It may also send the key to the other
// project, where it has not been used.
func (m *idempotencyMachine) RuleRetryCreate(tc hegel.TestCase) {
	if len(m.creates) == 0 {
		tc.Assume(false)
	}
	keys := slices.SortedFunc(maps.Keys(m.creates), func(a, b projectKey) int {
		return cmp.Or(cmp.Compare(a.project, b.project), strings.Compare(a.key, b.key))
	})
	k := keys[hegel.Draw(tc, hegel.Integers(0, len(keys)-1))]
	req := m.creates[k].request
	req.labels = slices.Clone(req.labels)
	slices.Reverse(req.labels)
	switch hegel.Draw(tc, hegel.Integers(0, 6)) {
	case 0:
		req.title = hegel.Draw(tc, hegel.SampledFrom(createTitles))
	case 1:
		req.text = hegel.Draw(tc, hegel.SampledFrom(createTexts))
	case 2:
		req.priority = hegel.Draw(tc, hegel.SampledFrom(createPriorities))
	case 3:
		req.owner = hegel.Draw(tc, hegel.SampledFrom(createOwners))
	case 4:
		req.labels = hegel.Draw(tc, hegel.UniqueLists(hegel.SampledFrom([]string{"bug", "docs"})).MaxSize(2))
	}
	p := k.project
	if hegel.Draw(tc, hegel.WeightedBooleans(0.15)) {
		p = 1 - p
	}
	m.create(tc, p, k.key, req)
}

func (m *idempotencyMachine) create(tc hegel.TestCase, p int, key string, req createRequest) {
	fields := req.fields()
	body := req.body()
	label := fmt.Sprintf("create in %d key=%q labels=%v %s", p, key, req.labels, fields)

	status, resp := m.send(tc, http.MethodPost, projectPath(m.projects[p])+"/issues", key, body)
	m.log = append(m.log, fmt.Sprintf("%s -> %d", label, status))
	var out struct {
		Issue struct {
			UID     string `json:"uid"`
			ShortID string `json:"short_id"`
		} `json:"issue"`
	}
	receipt, held := m.creates[projectKey{p, key}]
	switch {
	case key != "" && held && receipt.request.fields() == fields:
		if status != http.StatusOK || json.Unmarshal(resp, &out) != nil || out.Issue.UID != receipt.uid {
			m.fail(tc, "%s: retry should return issue %s, answered %d: %s", label, receipt.uid, status, resp)
		}
		m.expectEvents(tc, label, p, false)
	case key != "" && held:
		var e errorBody
		_ = json.Unmarshal(resp, &e)
		if status != http.StatusConflict || e.Error.Code != "idempotency_mismatch" || e.Error.Data["uid"] != receipt.uid {
			m.fail(tc, "%s: changed fields should conflict naming %s, answered %d: %s", label, receipt.uid, status, resp)
		}
		m.expectEvents(tc, label, p, false)
	default:
		if status != http.StatusOK || json.Unmarshal(resp, &out) != nil || out.Issue.UID == "" {
			m.fail(tc, "%s: answered %d: %s", label, status, resp)
		}
		if slices.ContainsFunc(m.issues, func(i *idempotencyIssue) bool { return i.uid == out.Issue.UID }) {
			m.fail(tc, "%s: a fresh create returned existing issue %s", label, out.Issue.UID)
		}
		m.issues = append(m.issues, &idempotencyIssue{uid: out.Issue.UID, shortID: out.Issue.ShortID, project: p, status: "open"})
		m.counts[p]++
		if key != "" {
			m.creates[projectKey{p, key}] = createReceipt{request: req, uid: out.Issue.UID}
		}
		m.expectEvents(tc, label, p, true)
	}
}

func (m *idempotencyMachine) pick(tc hegel.TestCase) (int, *idempotencyIssue) {
	if len(m.issues) == 0 {
		tc.Assume(false)
	}
	i := hegel.Draw(tc, hegel.Integers(0, len(m.issues)-1))
	return i, m.issues[i]
}

func (m *idempotencyMachine) RuleClose(tc hegel.TestCase) {
	i, issue := m.pick(tc)
	key := hegel.Draw(tc, hegel.SampledFrom(idempotencyKeys))
	message := hegel.Draw(tc, hegel.SampledFrom([]string{
		"Finished the retry case; the generated checks pass.",
		"Finished the retry case; the replay checks pass.",
	}))
	body := map[string]any{
		"actor": "user-a", "reason": "done", "message": message,
		"evidence": []map[string]any{{"type": "test", "command": "make test"}},
	}
	if key != "" {
		body["retry_protocol"] = "close-v1"
	}
	label := fmt.Sprintf("close %d key=%q message=%q (was %s)", i, key, message[len(message)-20:], issue.status)
	status, resp := m.send(tc, http.MethodPost, issuePathRef(m.projects[issue.project], issue.uid, "actions/close"), key, body)
	m.log = append(m.log, fmt.Sprintf("%s -> %d", label, status))
	var out struct {
		Reused        bool `json:"reused"`
		OriginalEvent *struct {
			UID string `json:"uid"`
		} `json:"original_event"`
		Event *struct {
			UID string `json:"uid"`
		} `json:"event"`
	}
	receipt, held := m.closes[projectKey{issue.project, key}]
	switch {
	case key != "" && held && receipt.issue == i && receipt.message == message:
		if status != http.StatusOK || json.Unmarshal(resp, &out) != nil || !out.Reused ||
			out.OriginalEvent == nil || out.OriginalEvent.UID != receipt.eventUID {
			m.fail(tc, "%s: exact retry should return original event %s, answered %d: %s", label, receipt.eventUID, status, resp)
		}
		m.expectEvents(tc, label, issue.project, false)
	case key != "" && held:
		if status != http.StatusConflict {
			m.fail(tc, "%s: key held by a different close should conflict, answered %d: %s", label, status, resp)
		}
		m.expectEvents(tc, label, issue.project, false)
	case issue.status == "closed":
		want := http.StatusOK
		if key != "" {
			want = http.StatusConflict // issue_already_closed
		}
		if status != want {
			m.fail(tc, "%s: closing a closed issue answered %d, want %d: %s", label, status, want, resp)
		}
		m.expectEvents(tc, label, issue.project, false)
	default:
		if status != http.StatusOK || json.Unmarshal(resp, &out) != nil || out.Event == nil {
			m.fail(tc, "%s: answered %d: %s", label, status, resp)
		}
		issue.status = "closed"
		if key != "" {
			m.closes[projectKey{issue.project, key}] = closeReceipt{issue: i, message: message, eventUID: out.Event.UID}
		}
		m.expectEvents(tc, label, issue.project, true)
	}
}

func (m *idempotencyMachine) RuleReopen(tc hegel.TestCase) {
	i, issue := m.pick(tc)
	label := fmt.Sprintf("reopen %d (was %s)", i, issue.status)
	status, resp := m.send(tc, http.MethodPost, issuePathRef(m.projects[issue.project], issue.uid, "actions/reopen"), "",
		map[string]any{"actor": "user-a"})
	m.log = append(m.log, fmt.Sprintf("%s -> %d", label, status))
	if status != http.StatusOK {
		m.fail(tc, "%s: answered %d: %s", label, status, resp)
	}
	wrote := issue.status == "closed"
	issue.status = "open"
	m.expectEvents(tc, label, issue.project, wrote)
}

func (m *idempotencyMachine) RuleComment(tc hegel.TestCase) {
	i, issue := m.pick(tc)
	key := hegel.Draw(tc, hegel.SampledFrom(idempotencyKeys))
	actor := hegel.Draw(tc, hegel.SampledFrom([]string{"user-a", "user-b"}))
	text := hegel.Draw(tc, hegel.SampledFrom([]string{"Retried once.", "Retried twice."}))
	ref := hegel.Draw(tc, hegel.SampledFrom([]string{issue.shortID, issue.uid, strings.ToLower(issue.uid)}))
	label := fmt.Sprintf("comment on %d via %s key=%q as %s %q", i, ref, key, actor, text)
	status, resp := m.send(tc, http.MethodPost, issuePathRef(m.projects[issue.project], ref, "comments"), key,
		map[string]any{"actor": actor, "body": text})
	m.log = append(m.log, fmt.Sprintf("%s -> %d", label, status))
	var out struct {
		Comment struct {
			UID string `json:"uid"`
		} `json:"comment"`
	}
	receipt, held := m.comments[issueKey{issue.uid, key}]
	switch {
	case key != "" && held && receipt.actor == actor && receipt.body == text:
		if status != http.StatusOK || json.Unmarshal(resp, &out) != nil || out.Comment.UID != receipt.commentUID {
			m.fail(tc, "%s: retry should return comment %s, answered %d: %s", label, receipt.commentUID, status, resp)
		}
		m.expectEvents(tc, label, issue.project, false)
	case key != "" && held:
		if status != http.StatusConflict {
			m.fail(tc, "%s: changed comment with a held key should conflict, answered %d: %s", label, status, resp)
		}
		m.expectEvents(tc, label, issue.project, false)
	default:
		if status != http.StatusOK || json.Unmarshal(resp, &out) != nil || out.Comment.UID == "" {
			m.fail(tc, "%s: answered %d: %s", label, status, resp)
		}
		issue.comments++
		if key != "" {
			m.comments[issueKey{issue.uid, key}] = commentReceipt{actor: actor, body: text, commentUID: out.Comment.UID}
		}
		m.expectEvents(tc, label, issue.project, true)
	}
}

func (m *idempotencyMachine) InvariantCountsMatchModel(tc hegel.TestCase) {
	for p, id := range m.projects {
		m.route(tc)
		status, body := m.doPath(http.MethodGet, projectPath(id)+"/issues?limit=1&sort=oldest&include_total=true", nil, "")
		var out struct {
			Total *int64 `json:"total"`
		}
		if status != http.StatusOK || json.Unmarshal(body, &out) != nil || out.Total == nil {
			m.fail(tc, "list project %d: %d %s", p, status, body)
		}
		if *out.Total != int64(m.counts[p]) {
			m.fail(tc, "project %d holds %d issues, model holds %d", p, *out.Total, m.counts[p])
		}
	}
	for i, issue := range m.issues {
		m.route(tc)
		status, body := m.doPath(http.MethodGet, issuePathRef(m.projects[issue.project], issue.uid, ""), nil, "")
		var out struct {
			Issue struct {
				Status string `json:"status"`
			} `json:"issue"`
			Comments []jsontext.Value `json:"comments"`
		}
		if status != http.StatusOK || json.Unmarshal(body, &out) != nil {
			m.fail(tc, "read issue %d: %d %s", i, status, body)
		}
		if out.Issue.Status != issue.status || len(out.Comments) != issue.comments {
			m.fail(tc, "issue %d reads %s with %d comments, model holds %s with %d",
				i, out.Issue.Status, len(out.Comments), issue.status, issue.comments)
		}
	}
}
