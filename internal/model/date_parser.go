package model

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ManilaLocation returns the Asia/Manila timezone (+08:00), falling back to a
// fixed +08:00 offset if system tzdata is unavailable.
func ManilaLocation() *time.Location {
	loc, err := time.LoadLocation("Asia/Manila")
	if err != nil {
		return time.FixedZone("Asia/Manila", 8*60*60)
	}
	return loc
}

// DateParser parses NEO LMS date strings (which typically omit the year) into
// timezone-aware Asia/Manila timestamps using school-year hints (e.g. SY25-26).
type DateParser struct {
	loc *time.Location
	now func() time.Time
}

// ParsedDate is the structured result of parsing a NEO LMS date/time label.
type ParsedDate struct {
	Time    time.Time
	HasTime bool
}

// NewDateParser constructs a DateParser rooted in Asia/Manila.
func NewDateParser() *DateParser {
	return &DateParser{
		loc: ManilaLocation(),
		now: time.Now,
	}
}

// NewDateParserWithClock constructs a DateParser with an injectable clock for deterministic tests.
func NewDateParserWithClock(now func() time.Time) *DateParser {
	if now == nil {
		now = time.Now
	}
	return &DateParser{
		loc: ManilaLocation(),
		now: now,
	}
}

var (
	datePrefixRe    = regexp.MustCompile(`(?i)^\s*(?:start|opens?|due|submitted|closed|end)\s*:\s*`)
	schoolYearRe    = regexp.MustCompile(`(?i)\bSY\s*(\d{2,4})\s*[-/]\s*(\d{2,4})\b`)
	relativeDateRe  = regexp.MustCompile(`(?i)^(today|tomorrow|yesterday)(?:\s*,?\s*(?:at\s+)?(.+))?$`)
	monthDayYearRe  = regexp.MustCompile(`(?i)^([A-Za-z]+)\.?\s+(\d{1,2})(?:\s*,\s*(\d{4}))?(?:\s*,?\s*(?:at\s+)?(\d{1,2}:\d{2}(?::\d{2})?\s*(?:am|pm)?))?$`)
	isoDateRe       = regexp.MustCompile(`^(\d{4})-(\d{2})-(\d{2})(?:[T\s](\d{2}):(\d{2})(?::(\d{2}))?)?$`)
	timeOnlyRe      = regexp.MustCompile(`(?i)^(\d{1,2}):(\d{2})(?::(\d{2}))?\s*(am|pm)?$`)
	spacesCollapseRe = regexp.MustCompile(`\s+`)
)

// ParseSchoolYear extracts (startYear, endYear, ok) from a term or course title
// containing a token like "SY25-26" or "SY2025-2026".
func ParseSchoolYear(hint string) (startYear, endYear int, ok bool) {
	m := schoolYearRe.FindStringSubmatch(hint)
	if len(m) < 3 {
		return 0, 0, false
	}
	y1, err1 := strconv.Atoi(m[1])
	y2, err2 := strconv.Atoi(m[2])
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	if y1 < 100 {
		y1 += 2000
	}
	if y2 < 100 {
		y2 += 2000
	}
	if y2 < y1 {
		return 0, 0, false
	}
	return y1, y2, true
}

// Parse parses a raw NEO LMS date string (such as "Start: Jun 13, 11:00 am",
// "Due: May 2", "May 2, 2026, 11:59 pm", or "Tomorrow, 5:00 pm") into an
// Asia/Manila timestamp.
//
// Empty or sentinel values ("-", "None", "N/A", "No due date") return (nil, nil).
func (p *DateParser) Parse(raw, termHint string) (*ParsedDate, error) {
	cleaned := strings.TrimSpace(raw)
	if cleaned == "" {
		return nil, nil
	}
	cleaned = datePrefixRe.ReplaceAllString(cleaned, "")
	cleaned = strings.TrimSpace(spacesCollapseRe.ReplaceAllString(cleaned, " "))

	switch strings.ToLower(cleaned) {
	case "", "-", "--", "—", "none", "n/a", "no due date", "not set", "open":
		return nil, nil
	}

	refNow := p.now().In(p.loc)

	// 1. Relative dates: "Today", "Tomorrow, 5:00 pm", "Yesterday, 11:59 pm".
	if m := relativeDateRe.FindStringSubmatch(cleaned); len(m) >= 2 {
		base := time.Date(refNow.Year(), refNow.Month(), refNow.Day(), 0, 0, 0, 0, p.loc)
		switch strings.ToLower(m[1]) {
		case "tomorrow":
			base = base.AddDate(0, 0, 1)
		case "yesterday":
			base = base.AddDate(0, 0, -1)
		}
		if len(m) >= 3 && strings.TrimSpace(m[2]) != "" {
			hour, min, sec, err := parseClockTime(m[2])
			if err != nil {
				return nil, fmt.Errorf("parse relative date time %q: %w", raw, err)
			}
			return &ParsedDate{
				Time:    time.Date(base.Year(), base.Month(), base.Day(), hour, min, sec, 0, p.loc),
				HasTime: true,
			}, nil
		}
		return &ParsedDate{Time: base, HasTime: false}, nil
	}

	// 2. ISO-style dates: "2026-05-02" or "2026-05-02 14:30".
	if m := isoDateRe.FindStringSubmatch(cleaned); len(m) >= 4 {
		yr, _ := strconv.Atoi(m[1])
		mo, _ := strconv.Atoi(m[2])
		dy, _ := strconv.Atoi(m[3])
		if m[4] != "" {
			hr, _ := strconv.Atoi(m[4])
			mn, _ := strconv.Atoi(m[5])
			sc := 0
			if m[6] != "" {
				sc, _ = strconv.Atoi(m[6])
			}
			t := time.Date(yr, time.Month(mo), dy, hr, mn, sc, 0, p.loc)
			if t.Month() != time.Month(mo) || t.Day() != dy {
				return nil, fmt.Errorf("invalid calendar date %q", raw)
			}
			return &ParsedDate{Time: t, HasTime: true}, nil
		}
		t := time.Date(yr, time.Month(mo), dy, 0, 0, 0, 0, p.loc)
		if t.Month() != time.Month(mo) || t.Day() != dy {
			return nil, fmt.Errorf("invalid calendar date %q", raw)
		}
		return &ParsedDate{Time: t, HasTime: false}, nil
	}

	// 3. Standard NEO LMS month-day format: "Jun 13, 11:00 am", "May 2", "June 13, 2026, 2:30 pm".
	if m := monthDayYearRe.FindStringSubmatch(cleaned); len(m) >= 3 {
		month, ok := parseMonthName(m[1])
		if !ok {
			return nil, fmt.Errorf("unknown month %q in %q", m[1], raw)
		}
		day, err := strconv.Atoi(m[2])
		if err != nil || day < 1 || day > 31 {
			return nil, fmt.Errorf("invalid day %q in %q", m[2], raw)
		}

		var year int
		if m[3] != "" {
			year, err = strconv.Atoi(m[3])
			if err != nil {
				return nil, fmt.Errorf("invalid year %q in %q", m[3], raw)
			}
		} else {
			year = inferYear(month, day, termHint, refNow, p.loc)
		}

		hour, minute, sec := 0, 0, 0
		hasTime := false
		if m[4] != "" {
			hour, minute, sec, err = parseClockTime(m[4])
			if err != nil {
				return nil, fmt.Errorf("parse time in %q: %w", raw, err)
			}
			hasTime = true
		}

		t := time.Date(year, month, day, hour, minute, sec, 0, p.loc)
		if t.Month() != month || t.Day() != day {
			return nil, fmt.Errorf("invalid calendar date %q", raw)
		}
		return &ParsedDate{Time: t, HasTime: hasTime}, nil
	}

	return nil, fmt.Errorf("unrecognized NEO LMS date format %q", raw)
}

func inferYear(month time.Month, day int, termHint string, refNow time.Time, loc *time.Location) int {
	if startY, endY, ok := ParseSchoolYear(termHint); ok {
		// Philippine school year (e.g. SY25-26) spans Aug startY through Jul endY.
		if month >= time.August {
			return startY
		}
		return endY
	}

	// Without a school-year hint, choose the candidate year closest to refNow.
	bestYear := refNow.Year()
	bestDiff := time.Duration(1<<63 - 1)
	for _, candidate := range []int{refNow.Year() - 1, refNow.Year(), refNow.Year() + 1} {
		t := time.Date(candidate, month, day, 0, 0, 0, 0, loc)
		diff := t.Sub(refNow)
		if diff < 0 {
			diff = -diff
		}
		if diff < bestDiff {
			bestDiff = diff
			bestYear = candidate
		}
	}
	return bestYear
}

func parseClockTime(raw string) (hour, minute, second int, err error) {
	m := timeOnlyRe.FindStringSubmatch(strings.TrimSpace(raw))
	if len(m) < 3 {
		return 0, 0, 0, fmt.Errorf("invalid time %q", raw)
	}
	hour, err = strconv.Atoi(m[1])
	if err != nil {
		return 0, 0, 0, err
	}
	minute, err = strconv.Atoi(m[2])
	if err != nil || minute < 0 || minute > 59 {
		return 0, 0, 0, fmt.Errorf("invalid minute in %q", raw)
	}
	if m[3] != "" {
		second, err = strconv.Atoi(m[3])
		if err != nil || second < 0 || second > 59 {
			return 0, 0, 0, fmt.Errorf("invalid second in %q", raw)
		}
	}

	ampm := strings.ToLower(m[4])
	switch ampm {
	case "am":
		if hour < 1 || hour > 12 {
			return 0, 0, 0, fmt.Errorf("invalid 12-hour value %d in %q", hour, raw)
		}
		if hour == 12 {
			hour = 0
		}
	case "pm":
		if hour < 1 || hour > 12 {
			return 0, 0, 0, fmt.Errorf("invalid 12-hour value %d in %q", hour, raw)
		}
		if hour != 12 {
			hour += 12
		}
	case "":
		if hour < 0 || hour > 23 {
			return 0, 0, 0, fmt.Errorf("invalid 24-hour value %d in %q", hour, raw)
		}
	}
	return hour, minute, second, nil
}

func parseMonthName(raw string) (time.Month, bool) {
	switch strings.ToLower(strings.TrimSuffix(strings.TrimSpace(raw), ".")) {
	case "jan", "january":
		return time.January, true
	case "feb", "february":
		return time.February, true
	case "mar", "march":
		return time.March, true
	case "apr", "april":
		return time.April, true
	case "may":
		return time.May, true
	case "jun", "june":
		return time.June, true
	case "jul", "july":
		return time.July, true
	case "aug", "august":
		return time.August, true
	case "sep", "sept", "september":
		return time.September, true
	case "oct", "october":
		return time.October, true
	case "nov", "november":
		return time.November, true
	case "dec", "december":
		return time.December, true
	default:
		return 0, false
	}
}
