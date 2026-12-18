package model

import (
	"testing"
	"time"
)

func TestDateParserParse(t *testing.T) {
	loc := ManilaLocation()
	fixedNow := time.Date(2026, time.May, 1, 9, 0, 0, 0, loc)
	p := NewDateParserWithClock(func() time.Time { return fixedNow })

	tests := []struct {
		name     string
		raw      string
		termHint string
		wantNil  bool
		wantTime time.Time
		wantHasT bool
	}{
		{
			name:     "start with month day and am time using SY25-26",
			raw:      "Start: Jun 13, 11:00 am",
			termHint: "Term2-SY25-26",
			wantTime: time.Date(2026, time.June, 13, 11, 0, 0, 0, loc),
			wantHasT: true,
		},
		{
			name:     "start without comma between day and time",
			raw:      "Jul 18 4:42 pm",
			termHint: "Term3-SY25-26",
			wantTime: time.Date(2026, time.July, 18, 16, 42, 0, 0, loc),
			wantHasT: true,
		},
		{
			name:     "due date-only without time using SY25-26",
			raw:      "Due: May 2",
			termHint: "Term2-SY25-26",
			wantTime: time.Date(2026, time.May, 2, 0, 0, 0, 0, loc),
			wantHasT: false,
		},
		{
			name:     "due with pm time",
			raw:      "Due: Jun 13, 2:30 pm",
			termHint: "Term2-SY25-26",
			wantTime: time.Date(2026, time.June, 13, 14, 30, 0, 0, loc),
			wantHasT: true,
		},
		{
			name:     "autumn month in SY25-26 maps to start year 2025",
			raw:      "Oct 15, 11:59 pm",
			termHint: "Term1-SY25-26",
			wantTime: time.Date(2025, time.October, 15, 23, 59, 0, 0, loc),
			wantHasT: true,
		},
		{
			name:     "12 am midnight converts to 00:00",
			raw:      "May 5, 12:00 am",
			termHint: "Term2-SY25-26",
			wantTime: time.Date(2026, time.May, 5, 0, 0, 0, 0, loc),
			wantHasT: true,
		},
		{
			name:     "12 pm noon converts to 12:00",
			raw:      "May 5, 12:00 pm",
			termHint: "Term2-SY25-26",
			wantTime: time.Date(2026, time.May, 5, 12, 0, 0, 0, loc),
			wantHasT: true,
		},
		{
			name:     "explicit year overrides term hint",
			raw:      "Sep 1, 2027, 8:15 am",
			termHint: "Term2-SY25-26",
			wantTime: time.Date(2027, time.September, 1, 8, 15, 0, 0, loc),
			wantHasT: true,
		},
		{
			name:     "no term hint uses closest year to clock",
			raw:      "May 10, 5:00 pm",
			termHint: "",
			wantTime: time.Date(2026, time.May, 10, 17, 0, 0, 0, loc),
			wantHasT: true,
		},
		{
			name:     "relative tomorrow with time",
			raw:      "Due: Tomorrow, 11:59 pm",
			termHint: "",
			wantTime: time.Date(2026, time.May, 2, 23, 59, 0, 0, loc),
			wantHasT: true,
		},
		{
			name:     "relative today date-only",
			raw:      "Today",
			termHint: "",
			wantTime: time.Date(2026, time.May, 1, 0, 0, 0, 0, loc),
			wantHasT: false,
		},
		{
			name:     "iso date-only",
			raw:      "2026-06-20",
			termHint: "",
			wantTime: time.Date(2026, time.June, 20, 0, 0, 0, 0, loc),
			wantHasT: false,
		},
		{
			name:    "sentinel dash returns nil",
			raw:     "-",
			wantNil: true,
		},
		{
			name:    "sentinel no due date returns nil",
			raw:     "No due date",
			wantNil: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := p.Parse(tc.raw, tc.termHint)
			if err != nil {
				t.Fatalf("Parse(%q, %q) unexpected error: %v", tc.raw, tc.termHint, err)
			}
			if tc.wantNil {
				if got != nil {
					t.Fatalf("Parse(%q) = %+v, want nil", tc.raw, got)
				}
				return
			}
			if got == nil {
				t.Fatalf("Parse(%q) = nil, want %v", tc.raw, tc.wantTime)
			}
			if !got.Time.Equal(tc.wantTime) {
				t.Errorf("Parse(%q).Time = %v, want %v", tc.raw, got.Time, tc.wantTime)
			}
			if got.HasTime != tc.wantHasT {
				t.Errorf("Parse(%q).HasTime = %v, want %v", tc.raw, got.HasTime, tc.wantHasT)
			}
			_, offset := got.Time.Zone()
			if offset != 8*3600 {
				t.Errorf("Parse(%q) timezone offset = %d, want +28800 (Asia/Manila)", tc.raw, offset)
			}
		})
	}
}

func TestDateParserInvalidInputs(t *testing.T) {
	p := NewDateParser()
	for _, bad := range []string{"NotADate", "Feb 31, 2026", "May 5, 25:00"} {
		if got, err := p.Parse(bad, "Term2-SY25-26"); err == nil {
			t.Errorf("Parse(%q) = %+v, want error", bad, got)
		}
	}
}

func TestParseSchoolYear(t *testing.T) {
	y1, y2, ok := ParseSchoolYear("CS101-COURSE-Term2-SY25-26 (SAT-0900)")
	if !ok || y1 != 2025 || y2 != 2026 {
		t.Fatalf("ParseSchoolYear = (%d, %d, %v), want (2025, 2026, true)", y1, y2, ok)
	}
	y1, y2, ok = ParseSchoolYear("SY2026-2027")
	if !ok || y1 != 2026 || y2 != 2027 {
		t.Fatalf("ParseSchoolYear 4-digit = (%d, %d, %v), want (2026, 2027, true)", y1, y2, ok)
	}
	if _, _, ok := ParseSchoolYear("Operation Manual"); ok {
		t.Fatalf("expected ok=false for non-SY title")
	}
}
