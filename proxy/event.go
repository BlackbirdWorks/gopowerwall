package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/blackbirdworks/gopowerwall/models"
)

// eventCacheTTL bounds how often GET /event asks the upstream: the Tesla
// cloud is rate limited and a storm watch changes on a scale of minutes.
const eventCacheTTL = 30 * time.Second

var errEventNoData = errors.New("no event data available from the upstream")

var errEventUnsupported = errors.New("event detection needs a cloud, FleetAPI or TEDAPI connection")

type eventCache struct {
	at   time.Time
	body []byte
	mu   sync.Mutex
	// inferred is the sticky state of the inferred backup event.
	inferred bool
}

// liveStatus is the part of Tesla's energy_site live_status payload that
// /event reads.
type liveStatus struct {
	Response struct {
		StormModeActive *bool    `json:"storm_mode_active"`
		BatteryPower    *float64 `json:"battery_power"`
		GridPower       *float64 `json:"grid_power"`
		SolarPower      *float64 `json:"solar_power"`
		PercentCharged  *float64 `json:"percentage_charged"`
	} `json:"response"`
}

// backupEvents is the decoded TEDAPI GetBackupEvents result.
type backupEvents struct {
	ManualBackupEvent *struct {
		DurationSeconds float64 `json:"duration_seconds"`
	} `json:"manual_backup_event"`
	BackupEvents []json.RawMessage `json:"backup_events"`
}

// handleEvent serves GET /event, reusing a body cached for eventCacheTTL.
func (s *Server) handleEvent(ctx context.Context, w http.ResponseWriter, reqPath string) {
	w.Header().Set("Content-Type", "application/json")

	body, err := s.eventBody(ctx)
	if err != nil {
		s.recordStats(ctx, reqPath, false, true)
		status := http.StatusGatewayTimeout
		if errors.Is(err, errEventUnsupported) {
			status = http.StatusNotImplemented
		}
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]string{keyError: err.Error()})

		return
	}

	s.recordStats(ctx, reqPath, false, false)
	_, _ = w.Write(body)
}

func (s *Server) eventBody(ctx context.Context) ([]byte, error) {
	s.event.mu.Lock()
	defer s.event.mu.Unlock()

	if s.event.body != nil && time.Since(s.event.at) < eventCacheTTL {
		return s.event.body, nil
	}

	sig, err := s.eventSignals(ctx)
	if err != nil {
		return nil, err
	}
	sig.PreviouslyInferred = s.event.inferred
	ev := models.DeriveEvent(sig)
	body, err := json.Marshal(ev)
	if err != nil {
		return nil, err
	}
	s.event.inferred = ev.Inferred
	s.event.body, s.event.at = body, time.Now()

	return body, nil
}

// eventSignals gathers the observations behind /event. It fails when no
// primary signal could be read, so an outage is never reported as "none".
func (s *Server) eventSignals(ctx context.Context) (models.EventSignals, error) {
	var sig models.EventSignals
	var live any
	var liveErr error
	switch {
	case s.PW.IsCloud():
		sig.Source = models.EventSourceCloud
		live, liveErr = s.PW.GetCloudPower(ctx)
	case s.PW.IsFleetAPI():
		sig.Source = models.EventSourceFleetAPI
		live, liveErr = s.PW.GetFleetAPIStatus(ctx)
	case s.PW.IsTEDAPI():
		sig.Source = models.EventSourceTEDAPI
	default:
		return sig, errEventUnsupported
	}

	readOK := false
	if sig.Source != models.EventSourceTEDAPI {
		if liveErr != nil {
			return sig, fmt.Errorf("live status unavailable: %w", liveErr)
		}
		ls, err := decodeVia[liveStatus](live)
		if err != nil {
			return sig, fmt.Errorf("live status unreadable: %w", err)
		}
		sig.StormModeActive = ls.Response.StormModeActive
		sig.BatteryPowerW = ls.Response.BatteryPower
		sig.GridPowerW = ls.Response.GridPower
		sig.SolarPowerW = ls.Response.SolarPower
		sig.SOEPercent = ls.Response.PercentCharged
		readOK = true
	}

	if op, err := s.PW.Operation(ctx); err == nil {
		sig.RealMode = op.RealMode
		sig.ReservePercent = op.BackupReservePercent
		readOK = true
	}

	if s.PW.IsTEDAPI() {
		if n, ok := s.tedapiBackupEventCount(ctx); ok {
			sig.TEDAPIBackupEvents = n
			readOK = true
		}
	}

	if !readOK {
		return sig, errEventNoData
	}

	return sig, nil
}

// tedapiBackupEventCount returns the number of TEDAPI backup events, counting
// a manual one, and false when they could not be read.
func (s *Server) tedapiBackupEventCount(ctx context.Context) (int, bool) {
	raw, err := s.PW.GetBackupEvents(ctx)
	if err != nil {
		return 0, false
	}
	be, err := decodeVia[backupEvents](raw)
	if err != nil {
		return 0, false
	}
	n := len(be.BackupEvents)
	if be.ManualBackupEvent != nil {
		n++
	}

	return n, true
}

// decodeVia converts an untyped payload into T through JSON.
func decodeVia[T any](v any) (T, error) {
	var out T
	b, err := json.Marshal(v)
	if err != nil {
		return out, err
	}

	return out, json.Unmarshal(b, &out)
}
