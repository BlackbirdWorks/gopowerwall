package models_test

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/blackbirdworks/gopowerwall/models"
)

func TestDeriveEvent(t *testing.T) {
	t.Parallel()

	end := time.Date(2026, 12, 6, 2, 0, 0, 0, time.FixedZone("CST", -6*3600))

	for _, tc := range []struct {
		wantCharging *bool
		name         string
		wantKind     models.EventKind
		wantSource   string
		wantEnds     string
		in           models.EventSignals
	}{
		{
			name:       "storm watch from live status",
			in:         models.EventSignals{Source: "cloud", StormModeActive: new(true), RealMode: "self_consumption"},
			wantKind:   models.EventKindStormWatch,
			wantSource: "cloud",
		},
		{
			name:       "storm watch wins over backup mode",
			in:         models.EventSignals{Source: "fleetapi", StormModeActive: new(true), RealMode: "backup"},
			wantKind:   models.EventKindStormWatch,
			wantSource: "fleetapi",
		},
		{
			name: "tedapi backup event with end time in UTC",
			in: models.EventSignals{
				Source: "tedapi", TEDAPIBackupEvents: 1, BackupEndsAt: &end, ReservePercent: new(100.0),
			},
			wantKind:   models.EventKindBackup,
			wantSource: "tedapi",
			wantEnds:   "2026-12-06T08:00:00Z",
		},
		{
			name:       "cloud site with tedapi backup event reports tedapi",
			in:         models.EventSignals{Source: "cloud", TEDAPIBackupEvents: 2},
			wantKind:   models.EventKindBackup,
			wantSource: "tedapi",
		},
		{
			name:       "backup operation mode",
			in:         models.EventSignals{Source: "cloud", StormModeActive: new(false), RealMode: "backup"},
			wantKind:   models.EventKindBackup,
			wantSource: "cloud",
		},
		{
			name:       "nothing in effect",
			in:         models.EventSignals{Source: "cloud", StormModeActive: new(false), RealMode: "self_consumption"},
			wantKind:   models.EventKindNone,
			wantSource: "cloud",
		},
		{
			name: "grid charging heuristic does not make an event",
			in: models.EventSignals{
				Source: "cloud", BatteryPowerW: new(-10009.0), GridPowerW: new(14800.0), SolarPowerW: new(519.0),
			},
			wantKind:     models.EventKindNone,
			wantSource:   "cloud",
			wantCharging: new(true),
		},
		{
			name: "solar charging is not grid charging",
			in: models.EventSignals{
				Source: "cloud", BatteryPowerW: new(-3000.0), GridPowerW: new(-500.0), SolarPowerW: new(5000.0),
			},
			wantKind:     models.EventKindNone,
			wantSource:   "cloud",
			wantCharging: new(false),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ev := models.DeriveEvent(tc.in)
			assert.Equal(t, tc.wantKind, ev.Kind)
			assert.Equal(t, tc.wantKind != models.EventKindNone, ev.Active)
			assert.Equal(t, tc.wantSource, ev.Source)
			assert.Equal(t, tc.wantCharging, ev.GridCharging)
			if tc.wantEnds == "" {
				assert.Nil(t, ev.EndsAt)

				return
			}
			b, err := json.Marshal(ev)
			require.NoError(t, err)
			assert.JSONEq(t, `"`+tc.wantEnds+`"`, string(mustField(t, b, "ends_at")))
		})
	}
}

func mustField(t *testing.T, doc []byte, key string) json.RawMessage {
	t.Helper()

	var m map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(doc, &m))
	require.Contains(t, m, key)

	return m[key]
}

func TestEventJSONOmitsUnknownFields(t *testing.T) {
	t.Parallel()

	b, err := json.Marshal(models.DeriveEvent(models.EventSignals{Source: "cloud"}))
	require.NoError(t, err)
	assert.JSONEq(t, `{"active":false,"kind":"none","source":"cloud"}`, string(b))
}

func TestEventLiveStatusFixtureShape(t *testing.T) {
	t.Parallel()

	raw, err := os.ReadFile("testdata/event_live_status.json")
	require.NoError(t, err)
	var ls struct {
		Response struct {
			StormModeActive bool    `json:"storm_mode_active"`
			BatteryPower    float64 `json:"battery_power"`
		} `json:"response"`
	}
	require.NoError(t, json.Unmarshal(raw, &ls))
	assert.False(t, ls.Response.StormModeActive)
	assert.InDelta(t, -10009, ls.Response.BatteryPower, 0.5)
}
