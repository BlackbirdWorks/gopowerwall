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
	ev, err := models.ResolveEvent(sig)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(ev)
	if err != nil {
		return nil, err
	}
	s.event.inferred = ev.Inferred
	s.event.body, s.event.at = body, time.Now()

	return body, nil
}

// siteInfo is the part of Tesla's energy_site site_info payload that /event
// reads. Unlike the proxy's /api/operation view it keeps missing fields
// missing instead of substituting defaults.
type siteInfo struct {
	Response struct {
		BackupReservePercent *float64 `json:"backup_reserve_percent"`
		DefaultRealMode      string   `json:"default_real_mode"`
	} `json:"response"`
}

// eventSignals gathers the observations behind /event. It fails when the
// primary signal could not be read, so an outage is never reported as
// "none"; signals that are needed only to rule an event out set Incomplete.
func (s *Server) eventSignals(ctx context.Context) (models.EventSignals, error) {
	var sig models.EventSignals
	switch {
	case s.PW.IsCloud():
		sig.Source = models.EventSourceCloud
	case s.PW.IsFleetAPI():
		sig.Source = models.EventSourceFleetAPI
	case s.PW.IsTEDAPI():
		sig.Source = models.EventSourceTEDAPI
	default:
		return sig, errEventUnsupported
	}

	if sig.Source == models.EventSourceTEDAPI {
		op, err := s.PW.Operation(ctx)
		if err != nil {
			sig.Incomplete = true
		} else {
			sig.RealMode = op.RealMode
			sig.ReservePercent = op.BackupReservePercent
		}
	} else if err := s.cloudSignals(ctx, &sig); err != nil {
		return sig, err
	}

	if s.PW.IsTEDAPI() {
		n, ok := s.tedapiBackupEventCount(ctx)
		sig.TEDAPIBackupEvents = n
		sig.Incomplete = sig.Incomplete || !ok
	}

	return sig, nil
}

// cloudSignals reads live_status (required) and site_info (mode and reserve)
// for the cloud and FleetAPI sources.
func (s *Server) cloudSignals(ctx context.Context, sig *models.EventSignals) error {
	var live, cfg any
	var liveErr, cfgErr error
	if sig.Source == models.EventSourceFleetAPI {
		live, liveErr = s.PW.GetFleetAPIStatus(ctx)
		cfg, cfgErr = s.PW.GetFleetAPIInfo(ctx)
	} else {
		live, liveErr = s.PW.GetCloudPower(ctx)
		cfg, cfgErr = s.PW.GetCloudConfig(ctx)
	}
	if liveErr != nil {
		return fmt.Errorf("live status unavailable: %w", liveErr)
	}
	ls, err := decodeVia[liveStatus](live)
	if err != nil {
		return fmt.Errorf("live status unreadable: %w", err)
	}
	sig.StormModeActive = ls.Response.StormModeActive
	sig.BatteryPowerW = ls.Response.BatteryPower
	sig.GridPowerW = ls.Response.GridPower
	sig.SolarPowerW = ls.Response.SolarPower
	sig.SOEPercent = ls.Response.PercentCharged

	si, decErr := decodeVia[siteInfo](cfg)
	sig.Incomplete = cfgErr != nil || decErr != nil || si.Response.DefaultRealMode == ""
	if !sig.Incomplete {
		sig.RealMode = si.Response.DefaultRealMode
		sig.ReservePercent = si.Response.BackupReservePercent
	}

	return nil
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
