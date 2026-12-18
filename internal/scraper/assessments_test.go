package scraper

import (
	"testing"
	"time"

	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/model"
)

func TestParseTimerMinutes(t *testing.T) {
	tests := []struct {
		name string
		text string
		want int
		nil  bool
	}{
		{
			name: "labeled minutes",
			text: "Quiz Info\nTime limit: 45 minutes\nAttempts: 1",
			want: 45,
		},
		{
			name: "labeled hours and minutes",
			text: "Duration: 1 hour 30 mins",
			want: 90,
		},
		{
			name: "labeled hours only",
			text: "Time limit: 2 hours",
			want: 120,
		},
		{
			name: "unlabeled fallback",
			text: "You have 25 min to finish once started.",
			want: 25,
		},
		{
			name: "no timer present",
			text: "Max score: 100\nAttempts: Unlimited",
			nil:  true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseTimerMinutes(tc.text)
			if tc.nil {
				if got != nil {
					t.Fatalf("ParseTimerMinutes(%q) = %d, want nil", tc.text, *got)
				}
				return
			}
			if got == nil || *got != tc.want {
				t.Fatalf("ParseTimerMinutes(%q) = %v, want %d", tc.text, got, tc.want)
			}
		})
	}
}

func TestNormalizeSubmissionStatus(t *testing.T) {
	loc := model.ManilaLocation()
	now := time.Date(2026, time.May, 10, 12, 0, 0, 0, loc)
	futureDue := now.Add(24 * time.Hour)
	pastDue := now.Add(-24 * time.Hour)

	tests := []struct {
		name      string
		submitted string
		graded    string
		meta      string
		dueAt     *time.Time
		want      model.SubmissionStatus
	}{
		{
			name:      "not submitted before due date is pending",
			submitted: "-",
			dueAt:     &futureDue,
			want:      model.SubmissionStatusPending,
		},
		{
			name:      "not submitted after due date is late",
			submitted: "Not submitted",
			dueAt:     &pastDue,
			want:      model.SubmissionStatusLate,
		},
		{
			name:      "submitted yes but graded no (waiting for grade) is submitted",
			submitted: "Yes",
			graded:    "No",
			meta:      "Score\n\nWaiting for grade",
			dueAt:     &pastDue,
			want:      model.SubmissionStatusSubmitted,
		},
		{
			name:      "submitted yes and graded yes is completed",
			submitted: "Yes",
			graded:    "Yes",
			dueAt:     &pastDue,
			want:      model.SubmissionStatusCompleted,
		},
		{
			name:      "submitted timestamp ungraded is submitted",
			submitted: "May 9, 8:15 pm",
			graded:    "-",
			dueAt:     &futureDue,
			want:      model.SubmissionStatusSubmitted,
		},
		{
			name:      "submitted timestamp with grade is completed",
			submitted: "May 9, 8:15 pm",
			graded:    "95 / 100",
			dueAt:     &futureDue,
			want:      model.SubmissionStatusCompleted,
		},
		{
			name:      "explicitly late submission",
			submitted: "Submitted late (May 11)",
			dueAt:     &pastDue,
			want:      model.SubmissionStatusLate,
		},
		{
			name:      "closed quiz",
			submitted: "-",
			meta:      "This quiz is closed.",
			dueAt:     &pastDue,
			want:      model.SubmissionStatusClosed,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := NormalizeSubmissionStatus(tc.submitted, tc.graded, tc.meta, tc.dueAt, now)
			if got != tc.want {
				t.Fatalf("NormalizeSubmissionStatus = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestExtractLabeledLine(t *testing.T) {
	meta := "Grading\nStart: Jun 13, 11:00 am\nDue: Jun 13, 2:30 pm\nSubmitted: -"
	if got := extractLabeledLine(meta, "Start:", "Opens:"); got != "Jun 13, 11:00 am" {
		t.Fatalf("got %q, want %q", got, "Jun 13, 11:00 am")
	}
	if got := extractLabeledLine(meta, "Due:"); got != "Jun 13, 2:30 pm" {
		t.Fatalf("got %q, want %q", got, "Jun 13, 2:30 pm")
	}
}
