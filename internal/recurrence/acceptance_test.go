package recurrence

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// acceptanceCase is one entry of testdata/rrule_acceptance.json. The web
// parser (web/src/lib/recurrence/rrule.test.ts) reads the same file, so this
// test pins the server side of the contract both clients must agree on.
type acceptanceCase struct {
	Rule          string `json:"rule"`
	ServerAccepts bool   `json:"serverAccepts"`
}

func TestNextAcceptanceMatchesSharedFixture(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "rrule_acceptance.json"))
	require.NoError(t, err)
	var cases []acceptanceCase
	require.NoError(t, json.Unmarshal(data, &cases))
	require.NotEmpty(t, cases)

	for _, c := range cases {
		t.Run(c.Rule, func(t *testing.T) {
			_, err := Next(c.Rule, "2026-05-15", "UTC")
			if c.ServerAccepts {
				assert.NoError(t, err)
			} else {
				assert.Error(t, err)
			}
		})
	}
}
