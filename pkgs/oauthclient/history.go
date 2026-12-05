package oauthclient

import (
	"net/http"
	"net/url"
	"time"

	"github.com/blackbirdworks/gopowerwall/models"
)

// EncodeHistoryQuery encodes non-empty CalendarHistoryQuery fields as URL query parameters.
func EncodeHistoryQuery(q models.CalendarHistoryQuery) string {
	v := url.Values{}
	if q.Kind != "" {
		v.Set("kind", q.Kind)
	}
	if q.Duration != "" {
		v.Set("period", q.Duration)
	}
	if q.TimeZone != "" {
		v.Set("time_zone", q.TimeZone)
	}
	if q.Start != "" {
		v.Set("start_date", q.Start)
	}
	if q.End != "" {
		v.Set("end_date", q.End)
	}

	return v.Encode()
}

// ClientWithTimeout returns base when timeout <= 0, or a shallow copy of base
// with Timeout overridden to timeout so the underlying Transport and OAuth2
// token refresh are reused without mutating base.
func ClientWithTimeout(base *http.Client, timeout time.Duration) *http.Client {
	if base == nil || timeout <= 0 {
		return base
	}
	copyClient := *base
	copyClient.Timeout = timeout

	return &copyClient
}
