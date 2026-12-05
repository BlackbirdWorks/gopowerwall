package models

import "time"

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
	// Active is true when any storm watch or backup event is in effect.
	Active bool `json:"active"`
}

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
	// Source is the connection the signals came from.
	Source string
	// RealMode is the operation mode from the operation endpoint.
	RealMode string
	// TEDAPIBackupEvents is the number of TEDAPI backup events, including a
	// manual one.
	TEDAPIBackupEvents int
}

// DeriveEvent turns raw signals into an [Event]. A storm watch wins over a
// backup event; a backup event is a non-empty TEDAPI event list or the
// "backup" operation mode. Everything else is kind "none".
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
	}
	ev.Active = ev.Kind != EventKindNone

	if ev.EndsAt != nil {
		utc := ev.EndsAt.UTC()
		ev.EndsAt = &utc
	}

	return ev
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
