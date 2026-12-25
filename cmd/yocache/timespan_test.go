package main

import (
	"testing"
	"time"
)

func TestParseTimeSpan(t *testing.T) {
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	for in, want := range map[string]time.Time{
		"720h":     now.Add(-720 * time.Hour),
		"30d":      now.Add(-720 * time.Hour),
		"26w":      now.AddDate(0, 0, -182),
		"1w2d3h4m": now.Add(-(9*24+3)*time.Hour - 4*time.Minute),
		"1.5d":     now.Add(-36 * time.Hour),
		"6m":       now.Add(-6 * time.Minute),
		"0":        now,
		"P180D":    now.AddDate(0, 0, -180),
		"P2W":      now.AddDate(0, 0, -14),
		"P0.5D":    now.Add(-12 * time.Hour),
		"PT12H":    now.Add(-12 * time.Hour),
		"PT6M":     now.Add(-6 * time.Minute),
		"P6M":      time.Date(2026, 6, 25, 12, 0, 0, 0, time.UTC),
		"P1Y2M3DT4H5M6.5S": time.Date(2025, 10, 25, 12, 0, 0, 0, time.UTC).
			Add(-(3*24+4)*time.Hour - 5*time.Minute - 6500*time.Millisecond),
	} {
		got, err := parseTimeSpan(in)
		if err != nil {
			t.Errorf("parseTimeSpan(%q): %v", in, err)
			continue
		}
		if b := got.before(now); !b.Equal(want) {
			t.Errorf("%q before %v = %v, want %v", in, now, b, want)
		}
		if got.String() != in {
			t.Errorf("String() = %q, want %q", got, in)
		}
	}
}

func TestParseTimeSpanInvalid(t *testing.T) {
	for _, in := range []string{
		"", "180", "d", "-5d", "1d-2h", "+5h", "2d1w", "6mo", "1y", "180 d",
		"P", "PT", "P1DT", "p180d", "P6", "P0,5D", "P0.5M", "P1.5Y", "P1.5DT6H", "-P1D", "P1H",
		"100000w", "P101Y", "P99999999999999999999D", "P99999999999999999999Y", "2562047h2000w",
	} {
		if got, err := parseTimeSpan(in); err == nil {
			t.Errorf("parseTimeSpan(%q) = %+v, want an error", in, got)
		}
	}
}
