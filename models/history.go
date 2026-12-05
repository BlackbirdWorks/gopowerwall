package models

import "time"

// CalendarHistoryQuery specifies parameters for querying site energy history
// (such as calendar_history or history) from Tesla Cloud or FleetAPI.
type CalendarHistoryQuery struct {
	Kind     string
	Duration string
	TimeZone string
	Start    string
	End      string
	Timeout  time.Duration
}
