// Package clock formats and parses timestamps the way the Python version wrote them:
// local time, seconds precision, numeric offset ("2026-12-07T10:00:00+01:00").
package clock

import (
	"strings"
	"time"
)

const layout = "2006-01-02T15:04:05-07:00"

// Now is the current time; tests may replace it.
var Now = time.Now

// Format renders t in local time with seconds precision and a numeric offset.
func Format(t time.Time) string { return t.Local().Format(layout) }

// NowISO is Format(Now()).
func NowISO() string { return Format(Now()) }

// FromMillis turns Unix milliseconds into Format's text.
func FromMillis(ms int64) string { return Format(time.UnixMilli(ms)) }

// Parse reads ISO 8601 timestamps as Python's datetime.fromisoformat does for the forms
// devmonitor meets: with or without fractional seconds, with "Z" or a numeric offset, or
// without a zone (taken as local time). ok is false for anything else.
func Parse(value string) (time.Time, bool) {
	v := strings.TrimSpace(value)
	if v == "" {
		return time.Time{}, false
	}
	if strings.HasSuffix(v, "Z") {
		v = v[:len(v)-1] + "+00:00"
	}
	for _, l := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999-07:00", layout} {
		if t, err := time.Parse(l, v); err == nil {
			return t, true
		}
	}
	for _, l := range []string{"2006-01-02T15:04:05.999999999", "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02"} {
		if t, err := time.ParseInLocation(l, v, time.Local); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// AgeSeconds is the time from value to now in seconds; ok is false when value does not parse.
func AgeSeconds(value string, now time.Time) (float64, bool) {
	t, ok := Parse(value)
	if !ok {
		return 0, false
	}
	return now.Sub(t).Seconds(), true
}
