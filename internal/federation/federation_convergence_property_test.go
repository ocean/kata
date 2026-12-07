package federation

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/config"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/db/pgstore/pgstoretest"
	"go.kenn.io/kata/internal/testenv"
	"hegel.dev/go/hegel"
)

// A hub and one push-enabled spoke both write to a federated project in
// random order, and SyncFederationOnce runs between them (push, then pull) at
// random points. After each sync:
//
//   - both replicas show the same issues, titles, bodies, statuses, labels,
//     comments, and metadata (the fold converges whichever side wrote);
//   - a second sync with nothing new writes no event on either side (ingest
//     and echo suppression are idempotent);
//   - each replica's event log carries every event UID at most once.
func TestFederationHubAndSpokeConvergeAfterSyncProperty(t *testing.T) {
	hub := testenv.New(t)
	spoke := testenv.New(t)
	runConvergenceMachine(t, convergenceNode{url: hub.URL, store: hub.DB}, convergenceNode{url: spoke.URL, store: spoke.DB})
}

// The same machine with the hub on PostgreSQL, so pgstore ingest and
// projection must agree with a SQLite spoke.
func TestFederationPostgresHubAndSpokeConvergeAfterSyncProperty(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres")
	}
	ctx := t.Context()
	dsn, cleanup := pgstoretest.NewDatabase(t, ctx)
	t.Cleanup(cleanup)
	store, err := pgstore.Open(ctx, dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	d := daemon.NewServer(daemon.ServerConfig{DB: store, StartedAt: time.Now().UTC()})
	t.Cleanup(func() { _ = d.Close() })
	server := httptest.NewServer(d.Handler())
	t.Cleanup(server.Close)
	spoke := testenv.New(t)
	runConvergenceMachine(t, convergenceNode{url: server.URL, store: store}, convergenceNode{url: spoke.URL, store: spoke.DB})
}

type convergenceNode struct {
	url   string
	store db.Storage
}

func runConvergenceMachine(t *testing.T, hub, spoke convergenceNode) {
	t.Helper()
	cases := 0
	hegel.Test(t, func(ht *hegel.T) {
		cases++
		machine := newConvergenceMachine(t.Context(), hub, spoke, fmt.Sprintf("hub-project-%d", cases))
		hegel.RunStateful(ht, machine, hegel.WithStatefulStepCount(40))
	}, hegel.WithTestCases(100), hegel.WithDatabase(t.TempDir()))
}

type convergenceReplica struct {
	name      string
	store     db.Storage
	projectID int64
}

type convergenceMachine struct {
	ctx        context.Context
	hub        convergenceReplica
	spoke      convergenceReplica
	credential config.FederationCredential
	issueUIDs  []string
	log        []string
}

// newConvergenceMachine binds a fresh federated hub project to a fresh spoke
// replica on the shared daemons, so each case starts from empty projects.
func newConvergenceMachine(ctx context.Context, hub, spoke convergenceNode, name string) *convergenceMachine {
	hubProject, err := hub.store.CreateProject(ctx, name)
	if err != nil {
		panic(fmt.Errorf("set up %s: %w", name, err))
	}
	if _, err := hub.store.EnableProjectFederation(ctx, hubProject.ID, "tester"); err != nil {
		panic(fmt.Errorf("set up %s: %w", name, err))
	}
	created, err := hub.store.CreateFederationEnrollment(ctx, db.CreateFederationEnrollmentParams{
		SpokeInstanceUID: spoke.store.InstanceUID(),
		ProjectID:        &hubProject.ID,
		Capabilities:     "pull,push",
		Actor:            "tester",
	})
	if err != nil {
		panic(fmt.Errorf("set up %s: %w", name, err))
	}
	spokeProject, err := spoke.store.CreateProjectWithUID(ctx, name, hubProject.UID)
	if err != nil {
		panic(fmt.Errorf("set up %s: %w", name, err))
	}
	if _, err := spoke.store.UpsertFederationBinding(ctx, db.FederationBinding{
		ProjectID:            spokeProject.ID,
		Role:                 db.FederationRoleSpoke,
		HubURL:               hub.url,
		HubProjectID:         hubProject.ID,
		HubProjectUID:        hubProject.UID,
		ReplayHorizonEventID: 1,
		PushEnabled:          true,
		Actor:                "tester",
		Enabled:              true,
	}); err != nil {
		panic(fmt.Errorf("set up %s: %w", name, err))
	}
	seed, _, err := hub.store.CreateIssue(ctx, db.CreateIssueParams{ProjectID: hubProject.ID, Title: "seed", Author: "tester"})
	if err != nil {
		panic(fmt.Errorf("set up %s: %w", name, err))
	}
	return &convergenceMachine{
		ctx:        ctx,
		issueUIDs:  []string{seed.UID},
		hub:        convergenceReplica{name: "hub", store: hub.store, projectID: hubProject.ID},
		spoke:      convergenceReplica{name: "spoke", store: spoke.store, projectID: spokeProject.ID},
		credential: config.FederationCredential{HubURL: hub.url, HubProjectID: hubProject.ID, Token: created.Token},
	}
}

func (m *convergenceMachine) fail(format string, args ...any) {
	panic(fmt.Sprintf("%s\nsteps:\n  %s", fmt.Sprintf(format, args...), strings.Join(m.log, "\n  ")))
}

func (m *convergenceMachine) replica(tc hegel.TestCase) convergenceReplica {
	if hegel.Draw(tc, hegel.Booleans()) {
		return m.hub
	}
	return m.spoke
}

// localIssue picks an issue the chosen replica already holds.
func (m *convergenceMachine) localIssue(tc hegel.TestCase, r convergenceReplica) (db.Issue, bool) {
	var held []db.Issue
	for _, uid := range m.issueUIDs {
		issue, err := r.store.IssueByUID(m.ctx, uid, db.IncludeDeletedNo)
		if err == nil {
			held = append(held, issue)
		}
	}
	if len(held) == 0 {
		return db.Issue{}, false
	}
	return hegel.Draw(tc, hegel.SampledFrom(held)), true
}

func (m *convergenceMachine) wrote(r convergenceReplica, format string, args ...any) {
	m.log = append(m.log, r.name+": "+fmt.Sprintf(format, args...))
}

func (m *convergenceMachine) RuleCreateIssue(tc hegel.TestCase) {
	r := m.replica(tc)
	if len(m.issueUIDs) >= 4 {
		return
	}
	title := hegel.Draw(tc, hegel.SampledFrom([]string{"first", "second"}))
	issue, _, err := r.store.CreateIssue(m.ctx, db.CreateIssueParams{ProjectID: r.projectID, Title: title, Author: "tester"})
	if err != nil {
		m.fail("%s create issue: %v", r.name, err)
	}
	m.issueUIDs = append(m.issueUIDs, issue.UID)
	m.wrote(r, "create %s %q", issue.UID, title)
}

func (m *convergenceMachine) RuleEditIssue(tc hegel.TestCase) {
	r := m.replica(tc)
	issue, ok := m.localIssue(tc, r)
	if !ok {
		return
	}
	title := hegel.Draw(tc, hegel.SampledFrom([]string{"first", "second", "third"}))
	body := hegel.Draw(tc, hegel.SampledFrom([]string{"", "body", "other body"}))
	if _, _, _, err := r.store.EditIssue(m.ctx, db.EditIssueParams{IssueID: issue.ID, Title: &title, Body: &body, Actor: "tester"}); err != nil {
		m.fail("%s edit %s: %v", r.name, issue.UID, err)
	}
	m.wrote(r, "edit %s title=%q body=%q", issue.UID, title, body)
}

func (m *convergenceMachine) RuleCloseOrReopen(tc hegel.TestCase) {
	r := m.replica(tc)
	issue, ok := m.localIssue(tc, r)
	if !ok {
		return
	}
	var err error
	if issue.Status == "open" {
		_, _, _, err = r.store.CloseIssue(m.ctx, issue.ID, "done", "tester", "", nil)
	} else {
		_, _, _, err = r.store.ReopenIssue(m.ctx, issue.ID, "tester")
	}
	if err != nil {
		m.fail("%s close/reopen %s: %v", r.name, issue.UID, err)
	}
	m.wrote(r, "toggle status of %s from %s", issue.UID, issue.Status)
}

func (m *convergenceMachine) RuleLabel(tc hegel.TestCase) {
	r := m.replica(tc)
	issue, ok := m.localIssue(tc, r)
	if !ok {
		return
	}
	label := hegel.Draw(tc, hegel.SampledFrom([]string{"bug", "needs-review"}))
	labels, err := r.store.LabelsByIssue(m.ctx, issue.ID)
	if err != nil {
		m.fail("%s labels: %v", r.name, err)
	}
	if slices.ContainsFunc(labels, func(l db.IssueLabel) bool { return l.Label == label }) {
		_, err = r.store.RemoveLabelAndEvent(m.ctx, issue.ID, db.LabelEventParams{EventType: "issue.unlabeled", Label: label, Actor: "tester"})
		m.wrote(r, "unlabel %s %s", issue.UID, label)
	} else {
		_, _, err = r.store.AddLabelAndEvent(m.ctx, issue.ID, db.LabelEventParams{EventType: "issue.labeled", Label: label, Actor: "tester"})
		m.wrote(r, "label %s %s", issue.UID, label)
	}
	if err != nil {
		m.fail("%s label %s: %v", r.name, issue.UID, err)
	}
}

func (m *convergenceMachine) RuleComment(tc hegel.TestCase) {
	r := m.replica(tc)
	issue, ok := m.localIssue(tc, r)
	if !ok {
		return
	}
	body := hegel.Draw(tc, hegel.SampledFrom([]string{"looks good", "needs work"}))
	if _, _, err := r.store.CreateComment(m.ctx, db.CreateCommentParams{IssueID: issue.ID, Author: "tester", Body: body}); err != nil {
		m.fail("%s comment %s: %v", r.name, issue.UID, err)
	}
	m.wrote(r, "comment %s %q", issue.UID, body)
}

func (m *convergenceMachine) RulePatchMetadata(tc hegel.TestCase) {
	r := m.replica(tc)
	issue, ok := m.localIssue(tc, r)
	if !ok {
		return
	}
	key := hegel.Draw(tc, hegel.SampledFrom([]string{"area", "settings"}))
	// Nested JSON null leaves are left out: the fold drops them while the
	// direct write path stores them, a known divergence reported separately.
	value := hegel.Draw(tc, hegel.SampledFrom([]string{
		`null`, `"api"`, `"ui"`, `{"size":1}`, `{"size":2,"theme":"dark"}`, `{"theme":"light"}`, `[1,2]`,
	}))
	if _, err := r.store.PatchIssueMetadata(m.ctx, db.PatchIssueMetadataIn{
		IssueID: issue.ID, Actor: "tester", Patch: map[string]jsontext.Value{key: jsontext.Value(value)},
	}); err != nil {
		m.fail("%s patch metadata %s: %v", r.name, issue.UID, err)
	}
	m.wrote(r, "metadata %s %s=%s", issue.UID, key, value)
}

func (m *convergenceMachine) sync() {
	binding, err := m.spoke.store.FederationBindingByProject(m.ctx, m.spoke.projectID)
	if err != nil {
		m.fail("binding: %v", err)
	}
	if err := SyncFederationOnce(m.ctx, m.spoke.store, binding, m.credential); err != nil {
		m.fail("sync: %v", err)
	}
}

func (m *convergenceMachine) RuleSync(_ hegel.TestCase) {
	m.log = append(m.log, "sync")
	m.sync()
	m.checkConverged()

	hubBefore := m.eventUIDs(m.hub)
	spokeBefore := m.eventUIDs(m.spoke)
	m.sync()
	if hubAfter := m.eventUIDs(m.hub); !slices.Equal(hubAfter, hubBefore) {
		m.fail("idle sync wrote hub events: %d before, %d after", len(hubBefore), len(hubAfter))
	}
	if spokeAfter := m.eventUIDs(m.spoke); !slices.Equal(spokeAfter, spokeBefore) {
		m.fail("idle sync wrote spoke events: %d before, %d after", len(spokeBefore), len(spokeAfter))
	}
	m.checkConverged()
}

func (m *convergenceMachine) eventUIDs(r convergenceReplica) []string {
	events, err := r.store.EventsAfter(m.ctx, db.EventsAfterParams{ProjectID: r.projectID, Limit: 10000})
	if err != nil {
		m.fail("%s events: %v", r.name, err)
	}
	uids := make([]string, 0, len(events))
	seen := map[string]bool{}
	for _, ev := range events {
		if seen[ev.UID] {
			m.fail("%s holds event %s (%s) twice", r.name, ev.UID, ev.Type)
		}
		seen[ev.UID] = true
		uids = append(uids, ev.UID)
	}
	return uids
}

// replicaIssueView is what a reader of one issue sees on a replica.
type replicaIssueView struct {
	Title, Body, Status string
	Labels              []string
	Comments            []string
	Metadata            any
}

func (m *convergenceMachine) view(r convergenceReplica, uid string) (replicaIssueView, bool) {
	issue, err := r.store.IssueByUID(m.ctx, uid, db.IncludeDeletedNo)
	if err != nil {
		return replicaIssueView{}, false
	}
	v := replicaIssueView{Title: issue.Title, Body: issue.Body, Status: issue.Status}
	labels, err := r.store.LabelsByIssue(m.ctx, issue.ID)
	if err != nil {
		m.fail("%s labels: %v", r.name, err)
	}
	for _, l := range labels {
		v.Labels = append(v.Labels, l.Label)
	}
	slices.Sort(v.Labels)
	comments, err := r.store.CommentsByIssue(m.ctx, issue.ID)
	if err != nil {
		m.fail("%s comments: %v", r.name, err)
	}
	for _, c := range comments {
		v.Comments = append(v.Comments, c.UID+"="+c.Body)
	}
	slices.Sort(v.Comments)
	if err := json.Unmarshal([]byte(issue.Metadata), &v.Metadata); err != nil {
		m.fail("%s metadata %s: %v", r.name, issue.Metadata, err)
	}
	return v, true
}

func (m *convergenceMachine) checkConverged() {
	for _, uid := range m.issueUIDs {
		hubView, onHub := m.view(m.hub, uid)
		spokeView, onSpoke := m.view(m.spoke, uid)
		if !onHub || !onSpoke {
			m.fail("issue %s on hub=%v spoke=%v after sync", uid, onHub, onSpoke)
		}
		if !reflect.DeepEqual(hubView, spokeView) {
			m.fail("issue %s diverged after sync:\nhub:   %+v\nspoke: %+v", uid, hubView, spokeView)
		}
	}
}
