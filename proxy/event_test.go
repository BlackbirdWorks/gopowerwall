package proxy_test

import (
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/gopowerwall/powerwall"
)

func TestEventEndpointErrors(t *testing.T) {
	t.Parallel()

	newCloudPW := func(t *testing.T) *powerwall.Powerwall {
		t.Helper()
		dir := t.TempDir()
		pw, _ := powerwall.New(
			t.Context(),
			powerwall.WithCloudMode(true),
			powerwall.WithAuthPath(dir),
			powerwall.WithCacheFile(filepath.Join(dir, ".powerwall")),
		)
		require.NotNil(t, pw)

		return pw
	}

	for _, tc := range []struct {
		pw         func(t *testing.T) *powerwall.Powerwall
		name       string
		wantStatus int
	}{
		{
			name:       "local mode has no event signal",
			pw:         newDisconnectedPowerwall,
			wantStatus: http.StatusNotImplemented,
		},
		{
			name:       "unavailable cloud upstream is an error, not none",
			pw:         newCloudPW,
			wantStatus: http.StatusGatewayTimeout,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ts := newProxyServer(t, baseTestConfig(), tc.pw(t))
			// Twice: failures must not be cached as a result.
			for range 2 {
				resp, err := ts.Client().Get(ts.URL + "/event")
				require.NoError(t, err)
				body, err := io.ReadAll(resp.Body)
				require.NoError(t, resp.Body.Close())
				require.NoError(t, err)

				assert.Equal(t, tc.wantStatus, resp.StatusCode)
				assert.Equal(t, "application/json", resp.Header.Get("Content-Type"))
				var doc map[string]string
				require.NoError(t, json.Unmarshal(body, &doc))
				assert.NotEmpty(t, doc["error"])
				assert.NotContains(t, doc, "kind")
			}
		})
	}
}
