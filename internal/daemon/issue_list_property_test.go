package daemon_test

import (
	"cmp"
	"encoding/json/v2"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/db"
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
	newProject := func() db.Project {
		projects++
		project, err := env.DB.CreateProject(ctx, fmt.Sprintf("list-project-%d", projects))
		if err != nil {
			panic(err)
		}
		return project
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
	newProject := func() db.Project {
		projects++
		project, err := store.CreateProject(ctx, fmt.Sprintf("list-project-%d", projects))
		if err != nil {
			panic(err)
		}
		return project
	}
	runIssueListMachine(t, http.DefaultClient, newProject, urls...)
}

func runIssueListMachine(t *testing.T, client *http.Client, newProject func() db.Project, urls ...string) {
	t.Helper()
	hegel.Test(t, func(ht *hegel.T) {
		m := &issueListMachine{propertyAPI: propertyAPI{client: client, urls: urls}}
		for range 2 {
			project := newProject()
			m.projects = append(m.projects, project.ID)
			m.projectUIDs = append(m.projectUIDs, project.UID)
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
	parent    *listIssue
}

type issueListMachine struct {
	propertyAPI
	projects    []int64
	projectUIDs []string
	issues      []*listIssue // in creation order
	log         []string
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
	if issue.status == "closed" && hegel.Draw(tc, hegel.WeightedBooleans(0.7)) {
		// Mostly close another, so closed_limit has closed issues to page.
		open := slices.DeleteFunc(slices.Clone(m.issues), func(i *listIssue) bool { return i.status != "open" })
		if len(open) > 0 {
			issue = open[hegel.Draw(tc, hegel.Integers(0, len(open)-1))]
		}
	}
	if issue.status == "open" {
		// A parent with open children refuses to close
		// (parent_has_open_children); the relationship machine checks that.
		if slices.ContainsFunc(m.issues, func(c *listIssue) bool { return c.parent == issue && c.status == "open" }) {
			tc.Assume(false)
		}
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

// RuleSetParent gives an issue a parent, possibly in the other project, or
// removes its parent, through PATCH links_delta.
func (m *issueListMachine) RuleSetParent(tc hegel.TestCase) {
	child := m.pick(tc)
	if child.parent != nil && hegel.Draw(tc, hegel.WeightedBooleans(0.3)) {
		m.write(tc, "remove parent of "+child.uid, http.MethodPatch, m.issuePath(child, ""),
			map[string]any{"actor": "user-a", "links_delta": map[string]any{"remove_parent": child.parent.uid}},
			func() { child.parent = nil })
		return
	}
	parent := m.pick(tc)
	for p := parent; p != nil; p = p.parent {
		if p == child {
			tc.Assume(false) // would close a parent cycle
		}
	}
	m.write(tc, "set parent of "+child.uid+" to "+parent.uid, http.MethodPatch, m.issuePath(child, ""),
		map[string]any{"actor": "user-a", "links_delta": map[string]any{"set_parent": parent.uid}},
		func() { child.parent = parent })
}

type snapshotView struct {
	Collection []struct {
		ID       int64      `json:"id"`
		UID      string     `json:"uid"`
		Status   string     `json:"status"`
		Owner    *string    `json:"owner"`
		Priority *int64     `json:"priority"`
		Labels   []string   `json:"labels"`
		ClosedAt *time.Time `json:"closed_at"`
	} `json:"collection"`
	ClosedTotal     *int `json:"closed_total"`
	CollectionLinks []struct {
		Type         string `json:"type"`
		FromIssueUID string `json:"from_issue_uid"`
		ToIssueUID   string `json:"to_issue_uid"`
		FromStatus   string `json:"from_status"`
	} `json:"collection_links"`
}

// The browser snapshot (docs/reference/http-api.md, Browser UI endpoints)
// must agree with the model and with the list route: for a drawn status,
// owner, and label filter (labels match any) in one project, collection
// holds exactly the matching issues with the fields a read shows;
// closed_limit keeps every open match and the closed_limit most recently
// closed matches, newest close first, with closed_total counting all closed
// matches; parent links in collection_links give each collection issue the
// child counts the list route reports; and, unless the filter includes
// ready, a repeated request with the returned ETag answers 304.
func (m *issueListMachine) RuleSnapshotMatchesModel(tc hegel.TestCase) {
	p := hegel.Draw(tc, hegel.Integers(0, 1))
	statuses := hegel.Draw(tc, hegel.UniqueLists(hegel.SampledFrom([]string{"open", "closed", "ready", "all"})).MaxSize(2))
	owners := hegel.Draw(tc, hegel.UniqueLists(hegel.SampledFrom(listOwners)).MaxSize(1))
	labels := hegel.Draw(tc, hegel.UniqueLists(hegel.SampledFrom(listLabels)).MaxSize(2))
	values := url.Values{"view": {"all"}, "project_uid": {m.projectUIDs[p]}, "limit": {"1000"}}
	for _, s := range statuses {
		values.Add("status", s)
	}
	for _, o := range owners {
		values.Add("owner", o)
	}
	for _, l := range labels {
		values.Add("label", l)
	}
	matches := func(issue *listIssue) bool {
		if issue.project != p {
			return false
		}
		if len(statuses) > 0 && !slices.Contains(statuses, "all") &&
			!slices.Contains(statuses, issue.status) && !(slices.Contains(statuses, "ready") && issue.status == "open") {
			return false
		}
		if len(owners) > 0 && !slices.Contains(owners, issue.owner) {
			return false
		}
		if len(labels) > 0 && !slices.ContainsFunc(labels, func(l string) bool { return issue.labels[l] }) {
			return false
		}
		return true
	}
	label := "snapshot?" + values.Encode()
	full, etag := m.snapshot(tc, label, values)
	var got, want []string
	for _, row := range full.Collection {
		got = append(got, row.UID)
	}
	for _, issue := range m.issues {
		if matches(issue) {
			want = append(want, issue.uid)
		}
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		m.fail(tc, "%s: collection %v, model expects %v\nmodel: %s", label, m.indexes(got), m.indexes(want), m.dump())
	}
	for _, row := range full.Collection {
		issue := m.issues[m.indexes([]string{row.UID})[0]]
		owner := ""
		if row.Owner != nil {
			owner = *row.Owner
		}
		if row.Status != issue.status || owner != issue.owner || !priorityEqualProperty(row.Priority, issue.priority) ||
			!slices.Equal(slices.Sorted(slices.Values(row.Labels)), slices.Sorted(maps.Keys(issue.labels))) {
			m.fail(tc, "%s: row %s reads %+v, model holds %+v", label, row.UID, row, *issue)
		}
	}
	m.checkChildCounts(tc, label, p, full)

	// A ready filter depends on the clock (expiring assignments, due
	// schedules), so its validator carries the read time and never repeats.
	if !slices.Contains(statuses, "ready") {
		if status, body := m.snapshotStatus(values, etag); etag == "" || status != http.StatusNotModified {
			m.fail(tc, "%s: If-None-Match with the ETag %q just returned answered %d, want 304: %s", label, etag, status, body)
		}
	}

	// closed_limit pages the closed matches. Drawn filters rarely leave
	// more than one closed match, so half the time page the whole project.
	if hegel.Draw(tc, hegel.WeightedBooleans(0.5)) {
		values = url.Values{"view": {"all"}, "project_uid": {m.projectUIDs[p]}, "limit": {"1000"}}
		label = "snapshot?" + values.Encode()
		full, _ = m.snapshot(tc, label, values)
	}
	type closed struct {
		uid string
		at  time.Time
		id  int64
	}
	var allClosed []closed
	var wantOpen []string
	for _, row := range full.Collection {
		if row.Status == "closed" {
			if row.ClosedAt == nil {
				m.fail(tc, "%s: closed row %s has no closed_at", label, row.UID)
			}
			allClosed = append(allClosed, closed{row.UID, *row.ClosedAt, row.ID})
		} else {
			wantOpen = append(wantOpen, row.UID)
		}
	}
	slices.SortFunc(allClosed, func(a, b closed) int {
		return cmp.Or(b.at.Compare(a.at), cmp.Compare(b.id, a.id))
	})
	// Up to every closed match, so the limit often cuts the closed set.
	k := hegel.Draw(tc, hegel.Integers(1, max(1, len(allClosed))))
	values.Set("closed_limit", strconv.Itoa(k))
	paged, _ := m.snapshot(tc, label+"&closed_limit="+strconv.Itoa(k), values)
	var wantClosed []string
	for _, c := range allClosed[:min(k, len(allClosed))] {
		wantClosed = append(wantClosed, c.uid)
	}
	var gotOpen, gotClosed []string
	for _, row := range paged.Collection {
		if row.Status == "closed" {
			gotClosed = append(gotClosed, row.UID)
		} else {
			gotOpen = append(gotOpen, row.UID)
		}
	}
	slices.Sort(gotOpen)
	slices.Sort(wantOpen)
	if !slices.Equal(gotOpen, wantOpen) || !slices.Equal(gotClosed, wantClosed) {
		m.fail(tc, "%s with closed_limit=%d: open %v closed %v, want open %v closed %v (newest close first)",
			label, k, m.indexes(gotOpen), m.indexes(gotClosed), m.indexes(wantOpen), m.indexes(wantClosed))
	}
	if paged.ClosedTotal == nil {
		m.fail(tc, "%s with closed_limit=%d: no closed_total", label, k)
	}
	if *paged.ClosedTotal != len(allClosed) {
		m.fail(tc, "%s with closed_limit=%d: closed_total %d, want %d", label, k, *paged.ClosedTotal, len(allClosed))
	}
	m.log = append(m.log, fmt.Sprintf("%s -> %d issues", label, len(full.Collection)))
}

// checkChildCounts counts parent links per collection issue and compares
// them with the model and with child_counts from the list route.
func (m *issueListMachine) checkChildCounts(tc hegel.TestCase, label string, p int, view snapshotView) {
	type counts struct{ open, total int }
	fromLinks := map[string]counts{}
	for _, link := range view.CollectionLinks {
		if link.Type != "parent" {
			continue
		}
		c := fromLinks[link.ToIssueUID]
		c.total++
		if link.FromStatus == "open" {
			c.open++
		}
		fromLinks[link.ToIssueUID] = c
	}
	m.route(tc)
	status, body := m.doPath(http.MethodGet, projectPath(m.projects[p])+"/issues?sort=oldest&limit=0", nil, "")
	var list struct {
		Issues []struct {
			UID         string `json:"uid"`
			ChildCounts *struct {
				Open  int `json:"open"`
				Total int `json:"total"`
			} `json:"child_counts"`
		} `json:"issues"`
	}
	if status != http.StatusOK || json.Unmarshal(body, &list) != nil {
		m.fail(tc, "list project %d: %d %s", p, status, body)
	}
	fromList := map[string]counts{}
	for _, issue := range list.Issues {
		if issue.ChildCounts != nil {
			fromList[issue.UID] = counts{issue.ChildCounts.Open, issue.ChildCounts.Total}
		}
	}
	for _, row := range view.Collection {
		var model counts
		for _, child := range m.issues {
			if child.parent != nil && child.parent.uid == row.UID {
				model.total++
				if child.status == "open" {
					model.open++
				}
			}
		}
		if fromLinks[row.UID] != model || fromList[row.UID] != model {
			m.fail(tc, "%s: issue %v has children %+v by collection_links and %+v by child_counts, model holds %+v",
				label, m.indexes([]string{row.UID}), fromLinks[row.UID], fromList[row.UID], model)
		}
	}
}

// snapshotStatus asks the daemon that served the last snapshot again, with
// If-None-Match.
func (m *issueListMachine) snapshotStatus(values url.Values, ifNoneMatch string) (int, []byte) {
	status, _, body := m.doFull(m.urls[m.current], http.MethodGet, "/api/v1/ui/snapshot?"+values.Encode(), nil,
		map[string]string{"If-None-Match": ifNoneMatch})
	return status, body
}

func (m *issueListMachine) snapshot(tc hegel.TestCase, label string, values url.Values) (snapshotView, string) {
	m.route(tc)
	status, header, body := m.doFull(m.urls[m.current], http.MethodGet, "/api/v1/ui/snapshot?"+values.Encode(), nil, nil)
	var view snapshotView
	if status != http.StatusOK || json.Unmarshal(body, &view) != nil {
		m.fail(tc, "%s: %d %s", label, status, body)
	}
	return view, header.Get("ETag")
}
