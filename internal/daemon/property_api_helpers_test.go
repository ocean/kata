package daemon_test

import (
	"bytes"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/kata/internal/daemon"
	"go.kenn.io/kata/internal/db/pgstore"
	"go.kenn.io/kata/internal/db/pgstore/pgstoretest"
	"hegel.dev/go/hegel"
)

// propertyAPI sends requests from inside Hegel cases. It returns status and
// body instead of failing the test, so a property can judge every answer,
// and it panics only when the request itself cannot be made.
type propertyAPI struct {
	client  *http.Client
	urls    []string
	current int // index into urls of the daemon the next request goes to
}

// route sends the next request to a daemon drawn at random.
func (a *propertyAPI) route(tc hegel.TestCase) {
	if len(a.urls) > 1 {
		a.current = hegel.Draw(tc, hegel.Integers(0, len(a.urls)-1))
	}
}

func (a *propertyAPI) doPath(method, path string, body any, ifMatch string) (int, []byte) {
	return a.doAt(a.urls[a.current], method, path, body, ifMatch)
}

func (a *propertyAPI) doAt(baseURL, method, path string, body any, ifMatch string) (int, []byte) {
	var headers map[string]string
	if ifMatch != "" {
		headers = map[string]string{"If-Match": ifMatch}
	}
	return a.doWithHeaders(baseURL, method, path, body, headers)
}

// doWithHeaders sends body as JSON, or as-is when it is a []byte.
func (a *propertyAPI) doWithHeaders(baseURL, method, path string, body any, headers map[string]string) (int, []byte) {
	status, _, out := a.doFull(baseURL, method, path, body, headers)
	return status, out
}

// doFull is doWithHeaders that also returns the response headers.
func (a *propertyAPI) doFull(baseURL, method, path string, body any, headers map[string]string) (int, http.Header, []byte) {
	var reader io.Reader
	if raw, ok := body.([]byte); ok {
		reader = bytes.NewReader(raw)
	} else if body != nil {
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
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	resp, err := a.client.Do(req) //nolint:gosec // test request to loopback URL
	if err != nil {
		panic(err)
	}
	defer func() { _ = resp.Body.Close() }()
	out, err := io.ReadAll(resp.Body)
	if err != nil {
		panic(err)
	}
	return resp.StatusCode, resp.Header, out
}

// newPostgresDaemons starts n daemons on one fresh PostgreSQL database with
// one project, and returns the project's ID, the daemons' URLs, and the
// database's DSN.
func newPostgresDaemons(t *testing.T, n int) (int64, []string, string) {
	t.Helper()
	ctx := t.Context()
	dsn, cleanup := pgstoretest.NewDatabase(t, ctx)
	t.Cleanup(cleanup)
	var urls []string
	var projectID int64
	for i := range n {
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
	return projectID, urls, dsn
}

// failureWithSteps formats a property failure with the steps that led to
// it, so the report survives even when the final replay's notes are lost.
func failureWithSteps(steps []string, format string, args ...any) string {
	return fmt.Sprintf(format, args...) + "\nsteps:\n  " + strings.Join(steps, "\n  ")
}
