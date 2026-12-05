package models

import (
	"errors"
	"time"
)

// EventKind classifies the storm-watch or backup event in effect at a site.
type EventKind string

// Event kinds reported by [Event].
const (
	// EventKindNone means no storm watch or backup event is in effect.
	EventKindNone EventKind = "none"
	// EventKindStormWatch means Tesla reports an active storm watch.
	EventKindStormWatch EventKind = "storm_watch"
	// EventKindBackup means a manual or scheduled max-backup event is in
	// effect, or the operation mode is "backup".
	EventKindBackup EventKind = "backup"
)

// Event data sources reported by [Event].
const (
	EventSourceCloud    = "cloud"
	EventSourceTEDAPI   = "tedapi"
	EventSourceFleetAPI = "fleetapi"
)

// gridChargeMinW is the smallest battery charge power, in watts, that
// [DeriveEvent] treats as deliberate grid charging.
const gridChargeMinW = 1000

// Thresholds for inferring a manual backup event, in watts and percent.
const (
	// inferEnterMarginW is how far battery charging must exceed solar
	// production to start an inferred event.
	inferEnterMarginW = 1000
	// inferStayMarginW is the lower margin that keeps an inferred event
	// active, so a brief dip does not clear it.
	inferStayMarginW = 300
	// inferSOEMarginPercent is how far the state of energy must be above
	// the backup reserve; below it the battery is just recovering to reserve.
	inferSOEMarginPercent = 2
)

// operationModeSelfConsumption is the only mode in which grid charging is
// not part of normal operation.
const operationModeSelfConsumption = "self_consumption"

// operationModeBackup is the real_mode value of a backup-only operation.
const operationModeBackup = "backup"

// Event is the document served by GET /event: whether a storm watch or
// backup event is in effect. Optional fields are omitted when unknown.
type Event struct {
	// EndsAt is when the event ends (UTC), when the source knows it.
	EndsAt *time.Time `json:"ends_at,omitempty"`
	// ReservePercent is the effective backup reserve while the event runs.
	ReservePercent *float64 `json:"reserve_percent,omitempty"`
	// GridCharging is a heuristic computed from live power: the battery is
	// charging well above solar production while importing from the grid.
	GridCharging *bool `json:"grid_charging,omitempty"`
	// Kind is "storm_watch", "backup" or "none".
	Kind EventKind `json:"kind"`
	// Source is "cloud", "tedapi" or "fleetapi".
	Source string `json:"source"`
	// RealMode is the operation mode as applied (for example "backup").
	RealMode string `json:"real_mode,omitempty"`
	// Inferred is true when a backup event is deduced from grid charging in
	// self_consumption mode rather than reported by Tesla. Omitted when false.
	Inferred bool `json:"inferred,omitempty"`
	// Active is true when any storm watch or backup event is in effect.
	Active bool `json:"active"`
}

// ErrEventIncomplete means a signal needed to rule an event out could not be
// read, so "no event" cannot be reported.
var ErrEventIncomplete = errors.New("event state indeterminate: a required signal is unavailable")

// EventSignals are the raw observations [DeriveEvent] combines. Pointer
// fields are nil when the source did not report the value.
type EventSignals struct {
	// StormModeActive is Tesla's live_status storm_mode_active flag.
	StormModeActive *bool
	// ReservePercent is the backup reserve from the operation endpoint.
	ReservePercent *float64
	// BatteryPowerW is battery power in watts, negative while charging.
	BatteryPowerW *float64
	// GridPowerW is grid power in watts, positive while importing.
	GridPowerW *float64
	// SolarPowerW is solar production in watts.
	SolarPowerW *float64
	// BackupEndsAt is the end of a TEDAPI backup event, when known.
	BackupEndsAt *time.Time
	// SOEPercent is the state of energy in percent (live_status
	// percentage_charged).
	SOEPercent *float64
	// Source is the connection the signals came from.
	Source string
	// RealMode is the operation mode from the operation endpoint.
	RealMode string
	// Incomplete is true when a signal needed for a conclusive "none" could
	// not be read (for example the operation mode or the TEDAPI events).
	Incomplete bool
	// PreviouslyInferred is true when the previous result was an inferred
	// event; it makes the inference sticky (hysteresis).
	PreviouslyInferred bool
	// TEDAPIBackupEvents is the number of TEDAPI backup events, including a
	// manual one.
	TEDAPIBackupEvents int
}

// DeriveEvent turns raw signals into an [Event]. A storm watch wins over a
// backup event; a backup event is a non-empty TEDAPI event list or the
// "backup" operation mode. Failing those, a manual max-charge event is
// inferred (Inferred true) because a Powerwall in self_consumption mode only
// charges from the grid for Storm Watch, a manual backup event, or to climb
// back to the reserve: the mode is self_consumption, storm mode is reported
// inactive, the battery charges at least 1 kW above solar while the site
// imports, and the state of energy is more than 2 points above the reserve.
// Once inferred, the event stays active while charging stays 300 W above
// solar and the state of energy stays above the reserve margin. The inference is a heuristic and
// cannot know the end time or target.
// Everything else is kind "none".
func DeriveEvent(in EventSignals) Event {
	ev := Event{
		Kind:           EventKindNone,
		Source:         in.Source,
		RealMode:       in.RealMode,
		ReservePercent: in.ReservePercent,
		GridCharging:   gridCharging(in),
	}

	switch {
	case in.StormModeActive != nil && *in.StormModeActive:
		ev.Kind = EventKindStormWatch
	case in.TEDAPIBackupEvents > 0:
		ev.Kind = EventKindBackup
		ev.Source = EventSourceTEDAPI
		ev.EndsAt = in.BackupEndsAt
	case in.RealMode == operationModeBackup:
		ev.Kind = EventKindBackup
	case inferManualBackup(in):
		ev.Kind = EventKindBackup
		ev.Inferred = true
	}
	ev.Active = ev.Kind != EventKindNone

	if ev.EndsAt != nil {
		utc := ev.EndsAt.UTC()
		ev.EndsAt = &utc
	}

	return ev
}

// ResolveEvent is [DeriveEvent] that refuses to report "none" when the
// signals are [EventSignals.Incomplete]; a positive result that rests on a
// successful signal is still returned.
func ResolveEvent(in EventSignals) (Event, error) {
	ev := DeriveEvent(in)
	if !ev.Active && in.Incomplete {
		return ev, ErrEventIncomplete
	}

	return ev, nil
}

func gridCharging(in EventSignals) *bool {
	if in.BatteryPowerW == nil || in.GridPowerW == nil {
		return nil
	}
	solar := 0.0
	if in.SolarPowerW != nil {
		solar = *in.SolarPowerW
	}
	charge := -*in.BatteryPowerW
	res := charge >= gridChargeMinW && *in.GridPowerW > 0 && charge > solar

	return &res
}

func inferManualBackup(in EventSignals) bool {
	if in.RealMode != operationModeSelfConsumption ||
		in.StormModeActive == nil || *in.StormModeActive ||
		in.BatteryPowerW == nil || in.GridPowerW == nil ||
		in.SOEPercent == nil || in.ReservePercent == nil {
		return false
	}
	if *in.SOEPercent <= *in.ReservePercent+inferSOEMarginPercent || *in.GridPowerW <= 0 {
		return false
	}
	if in.SolarPowerW == nil {
		return false
	}
	solar := *in.SolarPowerW
	charge := -*in.BatteryPowerW
	if in.PreviouslyInferred {
		return charge-solar >= inferStayMarginW
	}

	return charge >= gridChargeMinW && charge-solar >= inferEnterMarginW
}
