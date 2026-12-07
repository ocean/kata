package daemon_test

import (
	"encoding/json/v2"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/testenv"
	"hegel.dev/go/hegel"
)

// The list routes promise (docs/reference/http-api.md, Listing issues):
// sort=oldest and sort=created order by creation, ties by id, before the
// limit; next_cursor continues the same filtered scan; limit=0 returns every
// remaining match; include_total counts every match regardless of cursor and
// page size; the page size and include_total may change between pages.
//
// This drives issue writes in two fresh projects against a model and, after
// each, lists with a drawn filter set (status, label, exclude_label, owner or
// unowned, priority, priority=none, max_priority, meta) through the project
// route, the global route with project_id, or the global route with
// project_ids, walking every page with a drawn page size. The walk must
// return exactly the model's matches in creation order with no repeat or
// gap, every page but the last must be full, truncated, and carry a cursor,
// the last must be complete, and every total must equal the match count.
func TestIssueListRoutesMatchModelProperty(t *testing.T) {
	env := testenv.New(t)
	initLocalWorkspace(t, env, "example-workspace")
	ctx := t.Context()
	projects := 0
	newProject := func() int64 {
		projects++
		project, err := env.DB.CreateProject(ctx, fmt.Sprintf("list-project-%d", projects))
		if err != nil {
			panic(err)
		}
		return project.ID
	}
	runIssueListMachine(t, env.HTTP, newProject, env.URL)
}

// Shared mode: two daemons on one PostgreSQL database; each request goes to
// one drawn at random, so a cursor issued by one daemon is presented to the
// other.
func TestIssueListRoutesMatchModelAcrossPostgresDaemonsProperty(t *testing.T) {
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
		project, err := store.CreateProject(ctx, fmt.Sprintf("list-project-%d", projects))
		if err != nil {
			panic(err)
		}
		return project.ID
	}
	runIssueListMachine(t, http.DefaultClient, newProject, urls...)
}

func runIssueListMachine(t *testing.T, client *http.Client, newProject func() int64, urls ...string) {
	t.Helper()
	hegel.Test(t, func(ht *hegel.T) {
		m := &issueListMachine{
			propertyAPI: propertyAPI{client: client, urls: urls},
			projects:    []int64{newProject(), newProject()},
		}
		hegel.RunStateful(ht, m, hegel.WithStatefulStepCount(40))
	}, hegel.WithTestCases(100), hegel.WithDatabase(t.TempDir()))
}

var (
	listLabels    = []string{"bug", "docs", "needs-review"}
	listOwners    = []string{"user-a", "user-b"}
	listAttention = []string{"ok", "stuck"}
)

type listIssue struct {
	uid       string
	project   int
	status    string
	priority  *int64
	owner     string
	labels    map[string]bool
	attention string
}

type issueListMachine struct {
	propertyAPI
	projects []int64
	issues   []*listIssue // in creation order
	log      []string
}

func (m *issueListMachine) fail(tc hegel.TestCase, format string, args ...any) {
	for _, line := range m.log {
		tc.Note(line)
	}
	panic(failureWithSteps(m.log, format, args...))
}

func (m *issueListMachine) issuePath(issue *listIssue, suffix string) string {
	return issuePathRef(m.projects[issue.project], issue.uid, suffix)
}

// write sends a write that must succeed and applies it to the model.
func (m *issueListMachine) write(tc hegel.TestCase, label, method, path string, body any, apply func()) {
	m.route(tc)
	status, resp := m.doPath(method, path, body, "")
	m.log = append(m.log, fmt.Sprintf("%s -> %d", label, status))
	if status != http.StatusOK {
		m.fail(tc, "%s: answered %d: %s", label, status, resp)
	}
	apply()
}

func (m *issueListMachine) pick(tc hegel.TestCase) *listIssue {
	if len(m.issues) == 0 {
		tc.Assume(false)
	}
	return m.issues[hegel.Draw(tc, hegel.Integers(0, len(m.issues)-1))]
}

func (m *issueListMachine) RuleCreate(tc hegel.TestCase) {
	project := hegel.Draw(tc, hegel.Integers(0, 1))
	body := map[string]any{"actor": "user-a", "title": fmt.Sprintf("List issue %d", len(m.issues)), "force_new": true}
	issue := &listIssue{project: project, status: "open", labels: map[string]bool{}}
	if hegel.Draw(tc, hegel.Booleans()) {
		p := hegel.Draw(tc, hegel.Integers[int64](0, 4))
		body["priority"] = p
		issue.priority = &p
	}
	if hegel.Draw(tc, hegel.Booleans()) {
		issue.owner = hegel.Draw(tc, hegel.SampledFrom(listOwners))
		body["owner"] = issue.owner
	}
	labels := hegel.Draw(tc, hegel.UniqueLists(hegel.SampledFrom(listLabels)).MaxSize(2))
	if len(labels) > 0 {
		body["labels"] = labels
		for _, l := range labels {
			issue.labels[l] = true
		}
	}
	m.route(tc)
	status, resp := m.doPath(http.MethodPost, projectPath(m.projects[project])+"/issues", body, "")
	var out struct {
		Issue struct {
			UID string `json:"uid"`
		} `json:"issue"`
	}
	if status != http.StatusOK || json.Unmarshal(resp, &out) != nil || out.Issue.UID == "" {
		m.fail(tc, "create %v: %d %s", body, status, resp)
	}
	issue.uid = out.Issue.UID
	m.log = append(m.log, fmt.Sprintf("create #%d in project %d %v", len(m.issues), project, body))
	m.issues = append(m.issues, issue)
}

func (m *issueListMachine) RuleSetPriority(tc hegel.TestCase) {
	issue := m.pick(tc)
	if hegel.Draw(tc, hegel.WeightedBooleans(0.3)) {
		m.write(tc, "clear priority of "+issue.uid, http.MethodPatch, m.issuePath(issue, ""),
			map[string]any{"actor": "user-a", "clear_priority": true}, func() { issue.priority = nil })
		return
	}
	p := hegel.Draw(tc, hegel.Integers[int64](0, 4))
	m.write(tc, fmt.Sprintf("set priority %d on %s", p, issue.uid), http.MethodPatch, m.issuePath(issue, ""),
		map[string]any{"actor": "user-a", "set_priority": p}, func() { issue.priority = &p })
}

func (m *issueListMachine) RuleSetOwner(tc hegel.TestCase) {
	issue := m.pick(tc)
	owner := hegel.Draw(tc, hegel.SampledFrom(append([]string{""}, listOwners...)))
	m.write(tc, fmt.Sprintf("set owner %q on %s", owner, issue.uid), http.MethodPatch, m.issuePath(issue, ""),
		map[string]any{"actor": "user-a", "owner": owner}, func() { issue.owner = owner })
}

func (m *issueListMachine) RuleLabel(tc hegel.TestCase) {
	issue := m.pick(tc)
	label := hegel.Draw(tc, hegel.SampledFrom(listLabels))
	if hegel.Draw(tc, hegel.Booleans()) {
		m.write(tc, "add label "+label+" to "+issue.uid, http.MethodPost, m.issuePath(issue, "labels"),
			map[string]any{"actor": "user-a", "label": label}, func() { issue.labels[label] = true })
		return
	}
	m.write(tc, "remove label "+label+" from "+issue.uid, http.MethodDelete,
		m.issuePath(issue, "labels/"+label+"?actor=user-a"), nil, func() { delete(issue.labels, label) })
}

func (m *issueListMachine) RuleAttention(tc hegel.TestCase) {
	issue := m.pick(tc)
	value := hegel.Draw(tc, hegel.SampledFrom(append([]string{""}, listAttention...)))
	var patch any = value
	if value == "" {
		patch = nil
	}
	m.write(tc, fmt.Sprintf("set work.attention %q on %s", value, issue.uid), http.MethodPost, m.issuePath(issue, "metadata"),
		map[string]any{"actor": "user-a", "patch": map[string]any{"work.attention": patch}}, func() { issue.attention = value })
}

func (m *issueListMachine) RuleCloseOrReopen(tc hegel.TestCase) {
	issue := m.pick(tc)
	if issue.status == "open" {
		m.write(tc, "close "+issue.uid, http.MethodPost, m.issuePath(issue, "actions/close"), map[string]any{
			"actor": "user-a", "reason": "done",
			"message":  "Finished the list case; the generated checks pass.",
			"evidence": []map[string]any{{"type": "test", "command": "make test"}},
		}, func() {
			// Closing removes needs-review; reopening does not restore it
			// (docs/reference/cli.md, kata close).
			issue.status = "closed"
			delete(issue.labels, "needs-review")
		})
		return
	}
	m.write(tc, "reopen "+issue.uid, http.MethodPost, m.issuePath(issue, "actions/reopen"),
		map[string]any{"actor": "user-a"}, func() { issue.status = "open" })
}

// listFilter is one drawn query. The zero value of each field means no
// filter on it.
type listFilter struct {
	status        string
	labels        []string
	excludeLabels []string
	owner         string
	unowned       bool
	priority      string // "", "0".."4", or "none"
	maxPriority   string
	meta          string // "", "work.attention", or "work.attention=<value>"
}

func (f listFilter) matches(issue *listIssue) bool {
	if f.status != "" && issue.status != f.status {
		return false
	}
	for _, l := range f.labels {
		if !issue.labels[l] {
			return false
		}
	}
	for _, l := range f.excludeLabels {
		if issue.labels[l] {
			return false
		}
	}
	if f.unowned && issue.owner != "" {
		return false
	}
	if f.owner != "" && issue.owner != f.owner {
		return false
	}
	switch f.priority {
	case "":
	case "none":
		if issue.priority != nil {
			return false
		}
	default:
		if issue.priority == nil || strconv.FormatInt(*issue.priority, 10) != f.priority {
			return false
		}
	}
	if f.maxPriority != "" {
		limit, _ := strconv.ParseInt(f.maxPriority, 10, 64)
		if issue.priority == nil || *issue.priority > limit {
			return false
		}
	}
	switch f.meta {
	case "":
	case "work.attention":
		if issue.attention == "" {
			return false
		}
	default:
		if "work.attention="+issue.attention != f.meta {
			return false
		}
	}
	return true
}

func (f listFilter) query(values url.Values) {
	set := func(key, value string) {
		if value != "" {
			values.Set(key, value)
		}
	}
	set("status", f.status)
	for _, l := range f.labels {
		values.Add("label", l)
	}
	for _, l := range f.excludeLabels {
		values.Add("exclude_label", l)
	}
	set("owner", f.owner)
	if f.unowned {
		values.Set("unowned", "true")
	}
	set("priority", f.priority)
	set("max_priority", f.maxPriority)
	set("meta", f.meta)
}

func (m *issueListMachine) drawFilter(tc hegel.TestCase) listFilter {
	f := listFilter{
		status:        hegel.Draw(tc, hegel.SampledFrom([]string{"", "", "open", "closed"})),
		labels:        hegel.Draw(tc, hegel.UniqueLists(hegel.SampledFrom(listLabels)).MaxSize(2)),
		excludeLabels: hegel.Draw(tc, hegel.UniqueLists(hegel.SampledFrom(listLabels)).MaxSize(1)),
	}
	switch hegel.Draw(tc, hegel.Integers(0, 3)) {
	case 1:
		f.unowned = true
	case 2:
		f.owner = hegel.Draw(tc, hegel.SampledFrom(listOwners))
	}
	switch hegel.Draw(tc, hegel.Integers(0, 3)) {
	case 1:
		f.priority = "none"
	case 2:
		f.priority = strconv.Itoa(hegel.Draw(tc, hegel.Integers(0, 4)))
	}
	if f.priority != "none" && hegel.Draw(tc, hegel.Booleans()) {
		f.maxPriority = strconv.Itoa(hegel.Draw(tc, hegel.Integers(0, 4)))
	}
	switch hegel.Draw(tc, hegel.Integers(0, 3)) {
	case 1:
		f.meta = "work.attention"
	case 2:
		f.meta = "work.attention=" + hegel.Draw(tc, hegel.SampledFrom(listAttention))
	}
	return f
}

func (m *issueListMachine) RuleListAllPages(tc hegel.TestCase) {
	filter := m.drawFilter(tc)
	sort := hegel.Draw(tc, hegel.SampledFrom([]string{"oldest", "created"}))
	// Which route and which projects it reads.
	var path string
	var selected []int
	base := url.Values{}
	switch hegel.Draw(tc, hegel.Integers(0, 3)) {
	case 0:
		p := hegel.Draw(tc, hegel.Integers(0, 1))
		path, selected = projectPath(m.projects[p])+"/issues", []int{p}
	case 1:
		p := hegel.Draw(tc, hegel.Integers(0, 1))
		path, selected = "/api/v1/issues", []int{p}
		base.Set("project_id", strconv.FormatInt(m.projects[p], 10))
	case 2:
		p := hegel.Draw(tc, hegel.Integers(0, 1))
		path, selected = "/api/v1/issues", []int{p}
		base.Add("project_ids", strconv.FormatInt(m.projects[p], 10))
	default:
		path, selected = "/api/v1/issues", []int{0, 1}
		// Repeating a selected ID must not repeat its issues.
		base.Add("project_ids", strconv.FormatInt(m.projects[1], 10))
		base.Add("project_ids", strconv.FormatInt(m.projects[0], 10))
		base.Add("project_ids", strconv.FormatInt(m.projects[1], 10))
	}
	filter.query(base)
	base.Set("sort", sort)

	var want []string
	for _, issue := range m.issues {
		if slices.Contains(selected, issue.project) && filter.matches(issue) {
			want = append(want, issue.uid)
		}
	}
	if sort == "created" {
		slices.Reverse(want)
	}

	var got []string
	cursor := ""
	label := fmt.Sprintf("list %s?%s", path, base.Encode())
	for page := 0; ; page++ {
		if page > len(m.issues)+1 {
			m.fail(tc, "%s: pagination did not end after %d pages; got %v", label, page, got)
		}
		values := url.Values{}
		for k, v := range base {
			values[k] = slices.Clone(v)
		}
		limit := hegel.Draw(tc, hegel.Integers(0, 3))
		values.Set("limit", strconv.Itoa(limit))
		includeTotal := hegel.Draw(tc, hegel.Booleans())
		if includeTotal {
			values.Set("include_total", "true")
		}
		if cursor != "" {
			values.Set("cursor", cursor)
		}
		m.route(tc)
		status, body := m.doPath(http.MethodGet, path+"?"+values.Encode(), nil, "")
		var out struct {
			Issues []struct {
				UID string `json:"uid"`
			} `json:"issues"`
			Complete   bool   `json:"complete"`
			Truncated  bool   `json:"truncated"`
			NextCursor string `json:"next_cursor"`
			Total      *int64 `json:"total"`
		}
		if status != http.StatusOK || json.Unmarshal(body, &out) != nil {
			m.fail(tc, "%s page %d (limit %d): %d %s", label, page, limit, status, body)
		}
		if includeTotal && (out.Total == nil || *out.Total != int64(len(want))) {
			m.fail(tc, "%s page %d: total %v, model has %d matches", label, page, out.Total, len(want))
		}
		for _, issue := range out.Issues {
			got = append(got, issue.UID)
		}
		remaining := len(want) - (len(got) - len(out.Issues))
		more := limit > 0 && remaining > limit
		switch {
		case more && (len(out.Issues) != limit || !out.Truncated || out.Complete || out.NextCursor == ""):
			m.fail(tc, "%s page %d (limit %d, %d left): %d issues, truncated=%v complete=%v cursor=%q",
				label, page, limit, remaining, len(out.Issues), out.Truncated, out.Complete, out.NextCursor)
		case !more && (out.Truncated || !out.Complete || out.NextCursor != ""):
			m.fail(tc, "%s page %d (limit %d, %d left): %d issues, truncated=%v complete=%v cursor=%q",
				label, page, limit, remaining, len(out.Issues), out.Truncated, out.Complete, out.NextCursor)
		}
		if out.NextCursor == "" {
			break
		}
		cursor = out.NextCursor
	}
	m.log = append(m.log, fmt.Sprintf("%s -> %d issues", label, len(got)))
	if !slices.Equal(got, want) {
		m.fail(tc, "%s: walked %v, model expects %v\nmodel: %s", label, m.indexes(got), m.indexes(want), m.dump())
	}
}

func (m *issueListMachine) indexes(uids []string) []int {
	out := make([]int, 0, len(uids))
	for _, uid := range uids {
		out = append(out, slices.IndexFunc(m.issues, func(i *listIssue) bool { return i.uid == uid }))
	}
	return out
}

func (m *issueListMachine) dump() string {
	var lines []string
	for i, issue := range m.issues {
		priority := "none"
		if issue.priority != nil {
			priority = strconv.FormatInt(*issue.priority, 10)
		}
		lines = append(lines, fmt.Sprintf("#%d project=%d %s priority=%s owner=%q labels=%v attention=%q",
			i, issue.project, issue.status, priority, issue.owner, slices.Sorted(maps.Keys(issue.labels)), issue.attention))
	}
	return strings.Join(lines, "\n  ")
}
