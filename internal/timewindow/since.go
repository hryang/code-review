// Package timewindow parses shared --since timestamp and duration filters
// used by cr learn and cr stats.
package timewindow

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

const hoursPerDay = 24

// ParseSince parses RFC3339Nano, RFC3339, YYYY-MM-DD, Go durations, or Nd day
// shorthands relative to now.
func ParseSince(raw string, now time.Time) (time.Time, bool, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}, false, nil
	}
	if ts, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return ts.UTC(), true, nil
	}
	if ts, err := time.Parse(time.RFC3339, s); err == nil {
		return ts.UTC(), true, nil
	}
	if d, err := time.Parse(time.DateOnly, s); err == nil {
		return d.UTC(), true, nil
	}
	dur, err := parseExtendedDuration(s)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("invalid --since value %q: expected RFC3339, YYYY-MM-DD, duration, or Nd", s)
	}
	if dur < 0 {
		return time.Time{}, false, fmt.Errorf("invalid --since value %q: duration must be non-negative", s)
	}
	return now.UTC().Add(-dur), true, nil
}

func parseExtendedDuration(s string) (time.Duration, error) {
	if strings.HasSuffix(s, "d") && !strings.ContainsAny(s[:len(s)-1], "hmsu") {
		daysStr := strings.TrimSuffix(s, "d")
		days, err := strconv.ParseFloat(daysStr, 64)
		if err != nil || math.IsNaN(days) || math.IsInf(days, 0) {
			return 0, fmt.Errorf("invalid day duration %q", s)
		}
		return time.Duration(days * float64(hoursPerDay*time.Hour)), nil
	}
	return time.ParseDuration(s)
}
