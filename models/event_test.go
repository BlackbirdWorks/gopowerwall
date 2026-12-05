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

type sample struct {
	mode    string
	want    models.EventKind
	battery float64
	grid    float64
	solar   float64
	soe     float64
	storm   bool
	wantInf bool
}

func TestDeriveEventInferenceSequences(t *testing.T) {
	t.Parallel()

	const sc = "self_consumption"

	for _, tc := range []struct {
		name  string
		steps []sample
	}{
		{"live shape: enter and stay", []sample{
			{sc, models.EventKindBackup, -10009, 14800, 519, 53.5, false, true},
			{sc, models.EventKindBackup, -10009, 14800, 519, 54, false, true},
		}},
		{"stays through a dip, leaves when charging stops", []sample{
			{sc, models.EventKindBackup, -9000, 9000, 0, 50, false, true},
			{sc, models.EventKindBackup, -1200, 1300, 0, 51, false, true},
			{sc, models.EventKindBackup, -400, 500, 0, 51, false, true},
			{sc, models.EventKindNone, -100, 200, 0, 52, false, false},
		}},
		{"a dip below the entry threshold does not enter", []sample{
			{sc, models.EventKindNone, -600, 700, 0, 50, false, false},
		}},
		{"leaves at full when charging ends", []sample{
			{sc, models.EventKindBackup, -5000, 5000, 0, 99, false, true},
			{sc, models.EventKindNone, 0, 0, 0, 100, false, false},
		}},
		{"re-entry needs the entry threshold again", []sample{
			{sc, models.EventKindBackup, -9000, 9000, 0, 50, false, true},
			{sc, models.EventKindNone, -100, 200, 0, 50, false, false},
			{sc, models.EventKindNone, -500, 600, 0, 50, false, false},
		}},
		{"never in autonomous mode", []sample{
			{"autonomous", models.EventKindNone, -9000, 9000, 0, 50, false, false},
		}},
		{"never with unknown mode", []sample{
			{"", models.EventKindNone, -9000, 9000, 0, 50, false, false},
		}},
		{"never near reserve", []sample{
			{sc, models.EventKindNone, -9000, 9000, 0, 21, false, false},
			{sc, models.EventKindNone, -9000, 9000, 0, 22, false, false},
		}},
		{"leaves when soe falls to reserve", []sample{
			{sc, models.EventKindBackup, -9000, 9000, 0, 50, false, true},
			{sc, models.EventKindNone, -9000, 9000, 0, 21, false, false},
		}},
		{"solar charging is not an event", []sample{
			{sc, models.EventKindNone, -4000, 0, 6000, 50, false, false},
			{sc, models.EventKindNone, -4000, -100, 3500, 50, false, false},
		}},
		{"storm flag wins and is not inferred", []sample{
			{sc, models.EventKindBackup, -9000, 9000, 0, 50, false, true},
			{sc, models.EventKindStormWatch, -9000, 9000, 0, 50, true, false},
			{sc, models.EventKindBackup, -9000, 9000, 0, 50, false, true},
		}},
		{"explicit backup mode is not inferred", []sample{
			{"backup", models.EventKindBackup, -9000, 9000, 0, 50, false, false},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			prev := false
			for i, st := range tc.steps {
				reserve := 20.0
				ev := models.DeriveEvent(models.EventSignals{
					Source: "cloud", RealMode: st.mode, StormModeActive: &st.storm,
					BatteryPowerW: &st.battery, GridPowerW: &st.grid, SolarPowerW: &st.solar,
					SOEPercent: &st.soe, ReservePercent: &reserve, PreviouslyInferred: prev,
				})
				assert.Equal(t, st.want, ev.Kind, "step %d", i)
				assert.Equal(t, st.wantInf, ev.Inferred, "step %d", i)
				assert.Equal(t, st.want != models.EventKindNone, ev.Active, "step %d", i)
				assert.Equal(t, &reserve, ev.ReservePercent, "step %d", i)
				assert.Nil(t, ev.EndsAt)
				prev = ev.Inferred
			}
		})
	}
}

func TestDeriveEventUnknownSignalDoesNotInfer(t *testing.T) {
	t.Parallel()

	for name, drop := range map[string]func(*models.EventSignals){
		"no soe":     func(s *models.EventSignals) { s.SOEPercent = nil },
		"no reserve": func(s *models.EventSignals) { s.ReservePercent = nil },
		"no storm":   func(s *models.EventSignals) { s.StormModeActive = nil },
		"no battery": func(s *models.EventSignals) { s.BatteryPowerW = nil },
		"no grid":    func(s *models.EventSignals) { s.GridPowerW = nil },
		"no solar":   func(s *models.EventSignals) { s.SolarPowerW = nil },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			sig := models.EventSignals{
				Source:          "cloud",
				RealMode:        "self_consumption",
				StormModeActive: new(false),
				BatteryPowerW: new(
					-9000.0,
				),
				GridPowerW:     new(9000.0),
				SolarPowerW:    new(0.0),
				SOEPercent:     new(50.0),
				ReservePercent: new(20.0),
			}
			require.True(t, models.DeriveEvent(sig).Active)
			drop(&sig)
			assert.False(t, models.DeriveEvent(sig).Active)
		})
	}
}

func TestResolveEvent(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		want    models.EventKind
		in      models.EventSignals
		wantErr bool
	}{
		{
			name: "complete negative is none",
			in:   models.EventSignals{Source: "cloud", StormModeActive: new(false), RealMode: "self_consumption"},
			want: models.EventKindNone,
		},
		{
			name:    "mode unreadable: cannot rule out backup",
			in:      models.EventSignals{Source: "cloud", StormModeActive: new(false), Incomplete: true},
			wantErr: true,
		},
		{
			name:    "tedapi events unreadable: cannot rule out a manual event",
			in:      models.EventSignals{Source: "tedapi", RealMode: "self_consumption", Incomplete: true},
			wantErr: true,
		},
		{
			name: "storm watch still reported when mode is unreadable",
			in:   models.EventSignals{Source: "cloud", StormModeActive: new(true), Incomplete: true},
			want: models.EventKindStormWatch,
		},
		{
			name: "tedapi event still reported when the operation read failed",
			in:   models.EventSignals{Source: "tedapi", TEDAPIBackupEvents: 1, Incomplete: true},
			want: models.EventKindBackup,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ev, err := models.ResolveEvent(tc.in)
			if tc.wantErr {
				require.ErrorIs(t, err, models.ErrEventIncomplete)

				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, ev.Kind)
		})
	}
}
