package main

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// timeSpan is a length of time given on the command line, either in Go's
// duration syntax extended with days and weeks ("180d", "26w", "1d12h",
// "720h") or as an ISO 8601 duration ("P180D", "P6M", "PT12H").
//
// Months and years stay calendar units rather than becoming a fixed number
// of hours: "P6M" ago is the same day of the month six months back. The
// short form has no month or year, since its "m" already means minutes.
//
// It implements flag.Value.
type timeSpan struct {
	years, months int
	rest          time.Duration
	text          string // as given, for display
}

var (
	isoSpanRE = regexp.MustCompile(`^P(?:(\d+)Y)?(?:(\d+)M)?(?:(\d+(?:\.\d+)?)W)?(?:(\d+(?:\.\d+)?)D)?` +
		`(?:T(?:(\d+(?:\.\d+)?)H)?(?:(\d+(?:\.\d+)?)M)?(?:(\d+(?:\.\d+)?)S)?)?$`)
	shortSpanRE = regexp.MustCompile(`^(?:(\d+(?:\.\d+)?)w)?(?:(\d+(?:\.\d+)?)d)?(.*)$`)
)

const (
	day  = 24 * time.Hour
	week = 7 * day
	// maxSpanYears bounds every component, well inside time.Duration's
	// range of 292 years.
	maxSpanYears = 100
	maxSpan      = maxSpanYears * 366 * day
)

func parseTimeSpan(s string) (timeSpan, error) {
	bad := func(why string) (timeSpan, error) {
		return timeSpan{}, fmt.Errorf("invalid duration %q: %s", s, why)
	}
	span := timeSpan{text: s}

	if !strings.HasPrefix(s, "P") {
		m := shortSpanRE.FindStringSubmatch(s)
		if s == "" || m == nil {
			return bad("want e.g. 180d, 26w, 720h or P180D")
		}
		if err := span.add(m[1], week); err != nil {
			return bad(err.Error())
		}
		if err := span.add(m[2], day); err != nil {
			return bad(err.Error())
		}
		if m[3] != "" {
			d, err := time.ParseDuration(m[3])
			if err != nil || strings.ContainsAny(m[3], "+-") {
				return bad("want e.g. 180d, 26w, 720h or P180D")
			}
			if d > maxSpan-span.rest {
				return bad(errSpanTooLong.Error())
			}
			span.rest += d
		}
		return span, nil
	}

	if strings.Contains(s, ",") {
		return bad("use a dot as the decimal sign")
	}
	m := isoSpanRE.FindStringSubmatch(s)
	if m == nil || s == "P" || strings.HasSuffix(s, "T") {
		return bad("not an ISO 8601 duration such as P180D, P6M or PT12H (years and months must be whole)")
	}
	// ISO 8601 allows a fraction only in the last component.
	if i := strings.IndexByte(s, '.'); i >= 0 && strings.TrimLeft(s[i+1:], "0123456789") != s[len(s)-1:] {
		return bad("only the last component can have a fraction")
	}
	for _, c := range []struct {
		digits string
		into   *int
		max    int
	}{{m[1], &span.years, maxSpanYears}, {m[2], &span.months, maxSpanYears * 12}} {
		if c.digits == "" {
			continue
		}
		n, err := strconv.Atoi(c.digits)
		if err != nil || n > c.max {
			return bad(errSpanTooLong.Error())
		}
		*c.into = n
	}
	for i, unit := range []time.Duration{week, day, time.Hour, time.Minute, time.Second} {
		if err := span.add(m[3+i], unit); err != nil {
			return bad(err.Error())
		}
	}
	return span, nil
}

var errSpanTooLong = errors.New("too long")

// add adds number (decimal digits, or empty for none) of unit.
func (s *timeSpan) add(number string, unit time.Duration) error {
	if number == "" {
		return nil
	}
	n, err := strconv.ParseFloat(number, 64)
	if err != nil || n*float64(unit) > float64(maxSpan-s.rest) {
		return errSpanTooLong
	}
	s.rest += time.Duration(n * float64(unit))
	return nil
}

func (s timeSpan) isZero() bool { return s.years == 0 && s.months == 0 && s.rest == 0 }

// before returns the moment this long before t. Calendar units are counted
// in UTC, so a day is always 24 hours.
func (s timeSpan) before(t time.Time) time.Time {
	return t.UTC().AddDate(-s.years, -s.months, 0).Add(-s.rest)
}

func (s timeSpan) String() string { return s.text }

func (s *timeSpan) Set(v string) error {
	parsed, err := parseTimeSpan(v)
	if err != nil {
		return err
	}
	*s = parsed
	return nil
}
