package model

import (
	"testing"
	"time"
)

func TestHashIgnoresVolatileFields(t *testing.T) {
	t1 := time.Date(2026, time.May, 1, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(24 * time.Hour)

	c1 := Course{ID: "101", RawTitle: "CS101-Term2-SY25-26", IsActive: true, LastScrapedAt: t1}
	c2 := Course{ID: "101", RawTitle: "CS101-Term2-SY25-26", IsActive: true, LastScrapedAt: t2}
	if HashCourse(c1) != HashCourse(c2) {
		t.Fatalf("HashCourse should ignore LastScrapedAt")
	}

	s1 := LessonSection{
		ID:                   "501",
		LessonID:             "201",
		Title:                "Intro",
		CoverImageURL:        "https://lms.example/files/1/img.png?lmsauth=token-A",
		CoverImageStorageKey: "ab/abcdef.png",
		Links:                []Link{{Text: "B", URL: "https://b"}, {Text: "A", URL: "https://a"}},
		LastScrapedAt:        t1,
	}
	s2 := LessonSection{
		ID:                   "501",
		LessonID:             "201",
		Title:                "Intro",
		CoverImageURL:        "https://lms.example/files/1/img.png?lmsauth=token-B",
		CoverImageStorageKey: "ab/abcdef.png",
		Links:                []Link{{Text: "A", URL: "https://a"}, {Text: "B", URL: "https://b"}},
		LastScrapedAt:        t2,
	}
	if HashLessonSection(s1) != HashLessonSection(s2) {
		t.Fatalf("HashLessonSection should ignore expiring CoverImageURL token and link order")
	}
}

func TestDiffEngineClassifiesAddedUpdatedUnchangedRemoved(t *testing.T) {
	due := time.Date(2026, time.May, 10, 23, 59, 0, 0, ManilaLocation())
	timer := 45

	prev := Snapshot{
		Courses: []Course{
			{ID: "1", RawTitle: "CS101"},
			{ID: "2", RawTitle: "CS102"},
		},
		Assessments: []Assessment{
			{ID: "a1", CourseID: "1", Kind: AssessmentKindDropbox, Title: "Lab 1", DueAt: &due, SubmissionStatus: SubmissionStatusPending},
			{ID: "a2", CourseID: "1", Kind: AssessmentKindQuiz, Title: "Quiz 1", TimerMinutes: &timer, SubmissionStatus: SubmissionStatusPending},
			{ID: "a3", CourseID: "1", Kind: AssessmentKindOffline, Title: "Old Task", SubmissionStatus: SubmissionStatusPending},
		},
	}

	curr := Snapshot{
		Courses: []Course{
			{ID: "1", RawTitle: "CS101"}, // unchanged
			{ID: "3", RawTitle: "CS103"}, // added (course 2 removed)
		},
		Assessments: []Assessment{
			{ID: "a1", CourseID: "1", Kind: AssessmentKindDropbox, Title: "Lab 1", DueAt: &due, SubmissionStatus: SubmissionStatusPending},    // unchanged
			{ID: "a2", CourseID: "1", Kind: AssessmentKindQuiz, Title: "Quiz 1", TimerMinutes: &timer, SubmissionStatus: SubmissionStatusSubmitted}, // updated
			{ID: "a4", CourseID: "1", Kind: AssessmentKindFreeform, Title: "Essay 1", SubmissionStatus: SubmissionStatusPending},            // added (a3 removed)
		},
	}

	engine := NewDiffEngine()
	diff := engine.DiffSnapshots(prev, curr)
	sum := diff.Summary()

	if sum.CoursesAdded != 1 || sum.CoursesUpdated != 0 || sum.CoursesRemoved != 1 {
		t.Fatalf("unexpected course diff summary: %+v", sum)
	}
	if len(diff.CoursesUnchanged) != 1 || diff.CoursesUnchanged[0].ID != "1" {
		t.Fatalf("unexpected unchanged courses: %+v", diff.CoursesUnchanged)
	}
	if len(diff.CoursesRemovedIDs) != 1 || diff.CoursesRemovedIDs[0] != "2" {
		t.Fatalf("unexpected removed course IDs: %+v", diff.CoursesRemovedIDs)
	}

	if sum.AssessmentsAdded != 1 || sum.AssessmentsUpdated != 1 || sum.AssessmentsRemoved != 1 {
		t.Fatalf("unexpected assessment diff summary: %+v", sum)
	}
	if diff.AssessmentsUpdated[0].ID != "a2" || diff.AssessmentsAdded[0].ID != "a4" || diff.AssessmentsRemovedIDs[0] != "a3" {
		t.Fatalf("unexpected assessment diff items: added=%+v updated=%+v removed=%+v",
			diff.AssessmentsAdded, diff.AssessmentsUpdated, diff.AssessmentsRemovedIDs)
	}
	if sum.TotalChanges() != 5 {
		t.Fatalf("TotalChanges() = %d, want 5", sum.TotalChanges())
	}
}
