package oauthclient_test

import (
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/gopowerwall/models"
	"github.com/blackbirdworks/gopowerwall/pkgs/oauthclient"
)

func TestEncodeHistoryQuery(t *testing.T) {
	t.Parallel()

	type testCase struct {
		name  string
		want  string
		query models.CalendarHistoryQuery
	}

	for _, tc := range []testCase{
		{
			name:  "empty query produces empty string",
			query: models.CalendarHistoryQuery{},
			want:  "",
		},
		{
			name: "all fields encoded with period and date params",
			query: models.CalendarHistoryQuery{
				Kind:     "energy",
				Duration: "lifetime",
				TimeZone: "America/Los_Angeles",
				Start:    "2024-05-01T00:00:00-07:00",
				End:      "2024-05-02T00:00:00-07:00",
			},
			want: "end_date=2024-05-02T00%3A00%3A00-07%3A00" +
				"&kind=energy&period=lifetime" +
				"&start_date=2024-05-01T00%3A00%3A00-07%3A00" +
				"&time_zone=America%2FLos_Angeles",
		},
		{
			name: "partial query omits empty parameters",
			query: models.CalendarHistoryQuery{
				Kind:     "power",
				Duration: "day",
			},
			want: "kind=power&period=day",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tc.want, oauthclient.EncodeHistoryQuery(tc.query))
		})
	}
}

func TestClientWithTimeout(t *testing.T) {
	t.Parallel()

	type testCase struct {
		base        *http.Client
		name        string
		timeout     time.Duration
		wantNil     bool
		wantSamePtr bool
		wantTimeout time.Duration
	}

	baseClient := &http.Client{Timeout: 5 * time.Second}

	for _, tc := range []testCase{
		{
			name:        "nil base returns nil",
			base:        nil,
			timeout:     10 * time.Second,
			wantNil:     true,
			wantSamePtr: false,
		},
		{
			name:        "zero timeout returns base unchanged",
			base:        baseClient,
			timeout:     0,
			wantSamePtr: true,
			wantTimeout: 5 * time.Second,
		},
		{
			name:        "positive timeout returns shallow copy with new timeout",
			base:        baseClient,
			timeout:     30 * time.Second,
			wantSamePtr: false,
			wantTimeout: 30 * time.Second,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := oauthclient.ClientWithTimeout(tc.base, tc.timeout)
			if tc.wantNil {
				assert.Nil(t, got)

				return
			}
			require.NotNil(t, got)
			assert.Equal(t, tc.wantTimeout, got.Timeout)
			if tc.wantSamePtr {
				assert.Same(t, tc.base, got)
			} else {
				assert.NotSame(t, tc.base, got)
				assert.Equal(t, 5*time.Second, tc.base.Timeout)
			}
		})
	}
}
