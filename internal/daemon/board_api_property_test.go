package daemon_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/db/pgstore/pgstoretest"
	"go.kenn.io/kata/internal/testenv"
	"hegel.dev/go/hegel"
)

// The board chains its writes on the revision each one returns: it sends
// If-Match with the revision it showed, then with the revision the step
// before returned, and stops if a step returns anything but that revision
// plus one (or the same revision when nothing changed). This drives the
// write routes the board uses in random order and checks, after every step:
//
//   - a stale If-Match is refused with 412 and changes nothing;
//   - any refused write changes nothing;
//   - an accepted write moves the revision by exactly one when it changes
//     what a read shows, and leaves it alone when it changes nothing;
//   - the revision a write returns is the revision a read then shows;
//   - notify with replace:false never overwrites a request already held.
func TestBoardWriteRoutesKeepRevisionContractProperty(t *testing.T) {
	env := testenv.New(t)
	projectID := initLocalWorkspace(t, env, "spoke-project")
	runBoardIssueMachine(t, env.HTTP, projectID, env.URL)
}

// Shared mode: several daemons on one PostgreSQL database. Each request goes
// to a daemon chosen at random, so a write on one daemon is read back, and
// guarded, through another.
func TestBoardWriteRoutesKeepRevisionContractAcrossPostgresDaemonsProperty(t *testing.T) {
	if testing.Short() {
		t.Skip("requires postgres testcontainer")
	}
	ctx := t.Context()
	dsn, cleanup := pgstoretest.NewDatabase(t, ctx)
	t.Cleanup(cleanup)
	var urls []string
	var projectID int64
	for i := range 2 {
		store, err := pgstore.Open(ctx, dsn)
		require.NoError(t, err)
		t.Cleanup(func() { _ = store.Close() })
		if i == 0 {
			project, err := store.CreateProject(ctx, "spoke-project")
			require.NoError(t, err)
			projectID = project.ID
		}
		d := daemon.NewServer(daemon.ServerConfig{DB: store, StartedAt: time.Now().UTC()})
		t.Cleanup(func() { _ = d.Close() })
		server := httptest.NewServer(d.Handler())
		t.Cleanup(server.Close)
		urls = append(urls, server.URL)
	}
	runBoardIssueMachine(t, http.DefaultClient, projectID, urls...)
}

func runBoardIssueMachine(t *testing.T, client *http.Client, projectID int64, urls ...string) {
	t.Helper()
	cases := 0
	hegel.Test(t, func(ht *hegel.T) {
		cases++
		machine := &boardIssueMachine{client: client, urls: urls, projectID: projectID}
		machine.ref = machine.createIssue(fmt.Sprintf("Property issue %d", cases))
		hegel.RunStateful(ht, machine, hegel.WithStatefulStepCount(25))
	}, hegel.WithTestCases(25), hegel.WithDatabase(t.TempDir()))
}

type boardIssueMachine struct {
	client    *http.Client
	urls      []string
	current   int // index into urls of the daemon the next request goes to
	projectID int64
	ref       string
	log       []string
}

// issueView is what a read of the issue shows: the state the revision tracks.
type issueView struct {
	Revision int64
	Status   string
	Owner    string
	Labels   []string
	Metadata map[string]any
}

func (v issueView) sameStateAs(other issueView) bool {
	return v.Status == other.Status && v.Owner == other.Owner &&
		slices.Equal(v.Labels, other.Labels) && reflect.DeepEqual(v.Metadata, other.Metadata)
}

var (
	propertyActors     = []string{"user-a", "user-b"}
	propertyRecipients = []string{"agent-a", "agent-b"}
	propertyLabels     = []string{"needs-review", "bug"}
)

// ifMatchMode chooses how a guarded write is sent: unguarded, guarded with
// the revision a read shows, or guarded with an older one.
func (m *boardIssueMachine) ifMatch(tc hegel.TestCase, current int64) (header string, stale bool) {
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

func (m *boardIssueMachine) RuleClearOrSetAttention(tc hegel.TestCase) {
	value := hegel.Draw(tc, hegel.OneOf(
		hegel.Just[any](nil), hegel.Just[any]("ok"), hegel.Just[any]("stuck"), hegel.Just[any]("needs-human")))
	m.guardedWrite(tc, "patch work.attention", func(header string) (int, []byte) {
		return m.do(http.MethodPost, "metadata", map[string]any{
			"actor": "user-a", "patch": map[string]any{"work.attention": value},
		}, header)
	})
}

func (m *boardIssueMachine) RuleClearRequest(tc hegel.TestCase) {
	to := hegel.Draw(tc, hegel.SampledFrom(propertyRecipients))
	key := "notify." + base64URL(to)
	m.guardedWrite(tc, "clear request to "+to, func(header string) (int, []byte) {
		return m.do(http.MethodPost, "metadata", map[string]any{
			"actor": "user-a", "patch": map[string]any{key: nil},
		}, header)
	})
}

func (m *boardIssueMachine) RuleAddLabel(tc hegel.TestCase) {
	label := hegel.Draw(tc, hegel.SampledFrom(propertyLabels))
	m.guardedWrite(tc, "add label "+label, func(header string) (int, []byte) {
		return m.do(http.MethodPost, "labels", map[string]any{"actor": "user-a", "label": label}, header)
	})
}

func (m *boardIssueMachine) RuleRemoveLabel(tc hegel.TestCase) {
	label := hegel.Draw(tc, hegel.SampledFrom(propertyLabels))
	m.guardedWrite(tc, "remove label "+label, func(header string) (int, []byte) {
		return m.do(http.MethodDelete, "labels/"+label+"?actor=user-a", nil, header)
	})
}

func (m *boardIssueMachine) RuleClose(tc hegel.TestCase) {
	m.guardedWrite(tc, "close", func(header string) (int, []byte) {
		body := map[string]any{
			"actor": "user-a", "reason": "done",
			"message":  "Finished the property issue; the generated checks pass.",
			"evidence": []map[string]any{{"type": "test", "command": "make test"}},
		}
		if header != "" {
			body["retry_protocol"] = "close-v1"
		}
		return m.do(http.MethodPost, "actions/close", body, header)
	})
}

func (m *boardIssueMachine) RuleReopen(tc hegel.TestCase) {
	m.guardedWrite(tc, "reopen", func(header string) (int, []byte) {
		return m.do(http.MethodPost, "actions/reopen", map[string]any{"actor": "user-a"}, header)
	})
}

func (m *boardIssueMachine) RuleUnassign(tc hegel.TestCase) {
	m.guardedWrite(tc, "unassign", func(header string) (int, []byte) {
		return m.do(http.MethodPost, "actions/unassign", map[string]any{"actor": "user-a"}, header)
	})
}

// Claim takes no If-Match, so it is only checked as an unguarded write.
func (m *boardIssueMachine) RuleClaim(tc hegel.TestCase) {
	actor := hegel.Draw(tc, hegel.SampledFrom(propertyActors))
	before := m.read(tc)
	m.route(tc)
	status, body := m.do(http.MethodPost, "actions/claim", map[string]any{"actor": actor}, "")
	m.check(tc, "claim as "+actor, before, status, body, false)
}

// Notify with replace:false must refuse, and keep, a request already held.
func (m *boardIssueMachine) RuleAskWithoutReplacing(tc hegel.TestCase) {
	actor := hegel.Draw(tc, hegel.SampledFrom(propertyActors))
	to := hegel.Draw(tc, hegel.SampledFrom(propertyRecipients))
	message := hegel.Draw(tc, hegel.SampledFrom([]string{"Is this ready?", "Please review."}))
	before := m.read(tc)
	held, wasHeld := before.Metadata["notify."+base64URL(to)]
	m.route(tc)
	status, body := m.do(http.MethodPost, "notifications",
		map[string]any{"actor": actor, "to": to, "message": message, "replace": false}, "")
	label := fmt.Sprintf("ask %s as %s without replacing", to, actor)
	if wasHeld && before.Status == "open" && status != http.StatusConflict {
		m.fail(tc, "%s: %s already held %v, but the daemon answered %d: %s", label, to, held, status, body)
	}
	m.check(tc, label, before, status, body, false)
}

func (m *boardIssueMachine) RuleAskReplacing(tc hegel.TestCase) {
	actor := hegel.Draw(tc, hegel.SampledFrom(propertyActors))
	to := hegel.Draw(tc, hegel.SampledFrom(propertyRecipients))
	before := m.read(tc)
	m.route(tc)
	status, body := m.do(http.MethodPost, "notifications",
		map[string]any{"actor": actor, "to": to, "message": "Any update?"}, "")
	m.check(tc, fmt.Sprintf("ask %s as %s", to, actor), before, status, body, false)
}

// racingWrites are guarded writes that each change an issue no other one
// leaves it in, so two of them racing on one revision cannot both apply.
var racingWrites = []struct {
	label  string
	method string
	suffix string
	body   map[string]any
}{
	{"set attention stuck", http.MethodPost, "metadata", map[string]any{"actor": "user-a", "patch": map[string]any{"work.attention": "stuck"}}},
	{"set attention ok", http.MethodPost, "metadata", map[string]any{"actor": "user-b", "patch": map[string]any{"work.attention": "ok"}}},
	{"add label needs-review", http.MethodPost, "labels", map[string]any{"actor": "user-a", "label": "needs-review"}},
	{"add label bug", http.MethodPost, "labels", map[string]any{"actor": "user-b", "label": "bug"}},
}

// Two guarded writes sent at once with the same current revision, one to
// each daemon: at most one may apply, and the other must be refused with 412
// or be a no-op on the revision it was sent with.
func (m *boardIssueMachine) RuleRaceGuardedWrites(tc hegel.TestCase) {
	picks := hegel.Draw(tc, hegel.UniqueLists(hegel.Integers(0, len(racingWrites)-1)).MinSize(2).MaxSize(2))
	before := m.read(tc)
	header := fmt.Sprintf(`"rev-%d"`, before.Revision)
	type result struct {
		status int
		body   []byte
	}
	results := make([]result, 2)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, pick := range picks {
		write := racingWrites[pick]
		baseURL := m.urls[i%len(m.urls)]
		wg.Go(func() {
			<-start
			status, body := m.doAt(baseURL, write.method, issuePathRef(m.projectID, m.ref, write.suffix), write.body, header)
			results[i] = result{status, body}
		})
	}
	close(start)
	wg.Wait()
	after := m.read(tc)
	label := fmt.Sprintf("race %q and %q at %s", racingWrites[picks[0]].label, racingWrites[picks[1]].label, header)
	m.log = append(m.log, fmt.Sprintf("%s -> %d, %d (rev %d -> %d)", label,
		results[0].status, results[1].status, before.Revision, after.Revision))
	if after.Revision > before.Revision+1 {
		m.fail(tc, "%s: both writes applied, revision %d -> %d\nbefore %+v\nafter  %+v",
			label, before.Revision, after.Revision, before, after)
	}
	if after.Revision == before.Revision && !after.sameStateAs(before) {
		m.fail(tc, "%s: changed the issue without moving the revision\nbefore %+v\nafter  %+v", label, before, after)
	}
	applied := 0
	for _, r := range results {
		switch {
		case r.status == http.StatusPreconditionFailed:
		case r.status >= 200 && r.status < 300:
			returned, ok := returnedRevision(r.body)
			if !ok {
				m.fail(tc, "%s: accepted write returned no revision: %s", label, r.body)
			}
			if returned == before.Revision+1 {
				applied++
			} else if returned != before.Revision {
				m.fail(tc, "%s: accepted write returned revision %d, sent with %d", label, returned, before.Revision)
			}
		default:
			m.fail(tc, "%s: answered %d, want 2xx or 412: %s", label, r.status, r.body)
		}
	}
	if applied != int(after.Revision-before.Revision) {
		m.fail(tc, "%s: %d writes say they applied, but the revision moved %d -> %d",
			label, applied, before.Revision, after.Revision)
	}
}

// guardedWrite sends a write with a generated If-Match and checks the result.
func (m *boardIssueMachine) guardedWrite(tc hegel.TestCase, label string, write func(header string) (int, []byte)) {
	before := m.read(tc)
	header, stale := m.ifMatch(tc, before.Revision)
	m.route(tc)
	status, body := write(header)
	if header != "" {
		label += " with If-Match " + header
	}
	m.check(tc, label, before, status, body, stale)
}

func (m *boardIssueMachine) check(tc hegel.TestCase, label string, before issueView, status int, body []byte, stale bool) {
	after := m.read(tc)
	m.log = append(m.log, fmt.Sprintf("%s -> %d (rev %d -> %d, read from daemon %d)", label, status, before.Revision, after.Revision, m.current))
	accepted := status >= 200 && status < 300
	switch {
	case stale && status != http.StatusPreconditionFailed:
		m.fail(tc, "%s: stale If-Match answered %d, want 412: %s", label, status, body)
	case !accepted && (after.Revision != before.Revision || !after.sameStateAs(before)):
		m.fail(tc, "%s: refused with %d but changed the issue\nbefore %+v\nafter  %+v", label, status, before, after)
	case accepted && after.sameStateAs(before) && after.Revision != before.Revision:
		m.fail(tc, "%s: changed nothing a read shows but moved the revision %d -> %d\nstate %+v",
			label, before.Revision, after.Revision, after)
	case accepted && !after.sameStateAs(before) && after.Revision != before.Revision+1:
		m.fail(tc, "%s: changed the issue but moved the revision %d -> %d, want +1\nbefore %+v\nafter  %+v",
			label, before.Revision, after.Revision, before, after)
	}
	if accepted {
		if returned, ok := returnedRevision(body); ok && returned != after.Revision {
			m.fail(tc, "%s: response says revision %d, a read then shows %d", label, returned, after.Revision)
		}
	}
}

func (m *boardIssueMachine) fail(tc hegel.TestCase, format string, args ...any) {
	for _, line := range m.log {
		tc.Note(line)
	}
	panic(fmt.Sprintf(format, args...))
}

// route sends the next request to a daemon drawn at random.
func (m *boardIssueMachine) route(tc hegel.TestCase) {
	if len(m.urls) > 1 {
		m.current = hegel.Draw(tc, hegel.Integers(0, len(m.urls)-1))
	}
}

func (m *boardIssueMachine) read(tc hegel.TestCase) issueView {
	m.route(tc)
	status, body := m.do(http.MethodGet, "", nil, "")
	if status != http.StatusOK {
		m.fail(tc, "read issue: %d %s", status, body)
	}
	var out struct {
		Issue struct {
			Revision int64          `json:"revision"`
			Status   string         `json:"status"`
			Owner    *string        `json:"owner"`
			Labels   []string       `json:"labels"`
			Metadata map[string]any `json:"metadata"`
		} `json:"issue"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		m.fail(tc, "decode issue: %v: %s", err, body)
	}
	view := issueView{Revision: out.Issue.Revision, Status: out.Issue.Status, Metadata: out.Issue.Metadata}
	if out.Issue.Owner != nil {
		view.Owner = *out.Issue.Owner
	}
	view.Labels = slices.Sorted(slices.Values(out.Issue.Labels))
	return view
}

func (m *boardIssueMachine) createIssue(title string) string {
	status, body := m.doPath(http.MethodPost, projectPath(m.projectID)+"/issues",
		map[string]any{"actor": "user-a", "title": title}, "")
	var out struct {
		Issue struct {
			UID string `json:"uid"`
		} `json:"issue"`
	}
	if status != http.StatusOK || json.Unmarshal(body, &out) != nil || out.Issue.UID == "" {
		panic(fmt.Sprintf("create issue: %d %s", status, body))
	}
	return out.Issue.UID
}

func (m *boardIssueMachine) do(method, suffix string, body any, ifMatch string) (int, []byte) {
	return m.doAt(m.urls[m.current], method, issuePathRef(m.projectID, m.ref, suffix), body, ifMatch)
}

func (m *boardIssueMachine) doPath(method, path string, body any, ifMatch string) (int, []byte) {
	return m.doAt(m.urls[m.current], method, path, body, ifMatch)
}

func (m *boardIssueMachine) doAt(baseURL, method, path string, body any, ifMatch string) (int, []byte) {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			panic(err)
		}
		reader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequest(method, baseURL+path, reader) //nolint:noctx // a property step has no caller context
	if err != nil {
		panic(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if ifMatch != "" {
		req.Header.Set("If-Match", ifMatch)
	}
	resp, err := m.client.Do(req) //nolint:gosec // test request to loopback URL
	if err != nil {
		panic(err)
	}
	defer func() { _ = resp.Body.Close() }()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		panic(err)
	}
	return resp.StatusCode, out
}

func returnedRevision(body []byte) (int64, bool) {
	var out struct {
		Issue *struct {
			Revision *int64 `json:"revision"`
		} `json:"issue"`
	}
	if json.Unmarshal(body, &out) != nil || out.Issue == nil || out.Issue.Revision == nil {
		return 0, false
	}
	return *out.Issue.Revision, true
}

func base64URL(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
