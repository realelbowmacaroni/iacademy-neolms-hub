package model

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sort"
	"time"
)

// EntityType identifies the canonical domain table/type for diffing and sync mapping.
type EntityType string

const (
	EntityTypeCourse     EntityType = "course"
	EntityTypeLesson     EntityType = "lesson"
	EntityTypeSection    EntityType = "section"
	EntityTypeAssessment EntityType = "assessment"
)

// EntityKey uniquely identifies a canonical entity across types.
type EntityKey struct {
	Type EntityType
	ID   string
}

// DiffSummary holds compact change counts for logging and scrape_runs.summary_json.
type DiffSummary struct {
	CoursesAdded       int `json:"courses_added"`
	CoursesUpdated     int `json:"courses_updated"`
	CoursesRemoved     int `json:"courses_removed"`
	LessonsAdded       int `json:"lessons_added"`
	LessonsUpdated     int `json:"lessons_updated"`
	LessonsRemoved     int `json:"lessons_removed"`
	SectionsAdded      int `json:"sections_added"`
	SectionsUpdated    int `json:"sections_updated"`
	SectionsRemoved    int `json:"sections_removed"`
	AssessmentsAdded   int `json:"assessments_added"`
	AssessmentsUpdated int `json:"assessments_updated"`
	AssessmentsRemoved int `json:"assessments_removed"`
}

// TotalChanges returns the sum of all added, updated, and removed entities.
func (s DiffSummary) TotalChanges() int {
	return s.CoursesAdded + s.CoursesUpdated + s.CoursesRemoved +
		s.LessonsAdded + s.LessonsUpdated + s.LessonsRemoved +
		s.SectionsAdded + s.SectionsUpdated + s.SectionsRemoved +
		s.AssessmentsAdded + s.AssessmentsUpdated + s.AssessmentsRemoved
}

// SnapshotDiff captures the exact added, updated, unchanged, and removed entities
// between a previous state and a newly scraped Snapshot.
type SnapshotDiff struct {
	CoursesAdded       []Course
	CoursesUpdated     []Course
	CoursesUnchanged   []Course
	CoursesRemovedIDs  []string

	LessonsAdded       []Lesson
	LessonsUpdated     []Lesson
	LessonsUnchanged   []Lesson
	LessonsRemovedIDs  []string

	SectionsAdded      []LessonSection
	SectionsUpdated    []LessonSection
	SectionsUnchanged  []LessonSection
	SectionsRemovedIDs []string

	AssessmentsAdded      []Assessment
	AssessmentsUpdated    []Assessment
	AssessmentsUnchanged  []Assessment
	AssessmentsRemovedIDs []string
}

// Summary computes compact counts from the diff.
func (d SnapshotDiff) Summary() DiffSummary {
	return DiffSummary{
		CoursesAdded:       len(d.CoursesAdded),
		CoursesUpdated:     len(d.CoursesUpdated),
		CoursesRemoved:     len(d.CoursesRemovedIDs),
		LessonsAdded:       len(d.LessonsAdded),
		LessonsUpdated:     len(d.LessonsUpdated),
		LessonsRemoved:     len(d.LessonsRemovedIDs),
		SectionsAdded:      len(d.SectionsAdded),
		SectionsUpdated:    len(d.SectionsUpdated),
		SectionsRemoved:    len(d.SectionsRemovedIDs),
		AssessmentsAdded:   len(d.AssessmentsAdded),
		AssessmentsUpdated: len(d.AssessmentsUpdated),
		AssessmentsRemoved: len(d.AssessmentsRemovedIDs),
	}
}

// DiffEngine computes deterministic SHA-256 content hashes and diffs snapshots
// so downstream persistence and SyncSinks only write new or changed entities.
type DiffEngine struct{}

// NewDiffEngine constructs a DiffEngine.
func NewDiffEngine() *DiffEngine {
	return &DiffEngine{}
}

// StampHashes populates ContentHash on every Course, Lesson, LessonSection,
// and Assessment in snap in-place.
func (e *DiffEngine) StampHashes(snap *Snapshot) {
	if snap == nil {
		return
	}
	for i := range snap.Courses {
		snap.Courses[i].ContentHash = HashCourse(snap.Courses[i])
	}
	for i := range snap.Lessons {
		snap.Lessons[i].ContentHash = HashLesson(snap.Lessons[i])
	}
	for i := range snap.Sections {
		snap.Sections[i].ContentHash = HashLessonSection(snap.Sections[i])
	}
	for i := range snap.Assessments {
		snap.Assessments[i].ContentHash = HashAssessment(snap.Assessments[i])
	}
}

// DiffSnapshots compares two Snapshots after ensuring hashes are stamped.
func (e *DiffEngine) DiffSnapshots(prev, curr Snapshot) SnapshotDiff {
	prevCopy := prev
	e.StampHashes(&prevCopy)

	prevHashes := make(map[EntityKey]string,
		len(prevCopy.Courses)+len(prevCopy.Lessons)+len(prevCopy.Sections)+len(prevCopy.Assessments))
	for _, c := range prevCopy.Courses {
		prevHashes[EntityKey{Type: EntityTypeCourse, ID: c.ID}] = c.ContentHash
	}
	for _, l := range prevCopy.Lessons {
		prevHashes[EntityKey{Type: EntityTypeLesson, ID: l.ID}] = l.ContentHash
	}
	for _, s := range prevCopy.Sections {
		prevHashes[EntityKey{Type: EntityTypeSection, ID: s.ID}] = s.ContentHash
	}
	for _, a := range prevCopy.Assessments {
		prevHashes[EntityKey{Type: EntityTypeAssessment, ID: a.ID}] = a.ContentHash
	}

	return e.DiffAgainstHashes(prevHashes, curr)
}

// DiffAgainstHashes compares a map of previously stored entity hashes against
// a newly scraped Snapshot. Entities without a precomputed ContentHash are
// hashed on the fly.
func (e *DiffEngine) DiffAgainstHashes(prevHashes map[EntityKey]string, curr Snapshot) SnapshotDiff {
	var diff SnapshotDiff

	seenCourses := make(map[string]struct{}, len(curr.Courses))
	for _, c := range curr.Courses {
		if c.ContentHash == "" {
			c.ContentHash = HashCourse(c)
		}
		seenCourses[c.ID] = struct{}{}
		prevHash, exists := prevHashes[EntityKey{Type: EntityTypeCourse, ID: c.ID}]
		switch {
		case !exists:
			diff.CoursesAdded = append(diff.CoursesAdded, c)
		case prevHash != c.ContentHash:
			diff.CoursesUpdated = append(diff.CoursesUpdated, c)
		default:
			diff.CoursesUnchanged = append(diff.CoursesUnchanged, c)
		}
	}

	seenLessons := make(map[string]struct{}, len(curr.Lessons))
	for _, l := range curr.Lessons {
		if l.ContentHash == "" {
			l.ContentHash = HashLesson(l)
		}
		seenLessons[l.ID] = struct{}{}
		prevHash, exists := prevHashes[EntityKey{Type: EntityTypeLesson, ID: l.ID}]
		switch {
		case !exists:
			diff.LessonsAdded = append(diff.LessonsAdded, l)
		case prevHash != l.ContentHash:
			diff.LessonsUpdated = append(diff.LessonsUpdated, l)
		default:
			diff.LessonsUnchanged = append(diff.LessonsUnchanged, l)
		}
	}

	seenSections := make(map[string]struct{}, len(curr.Sections))
	for _, s := range curr.Sections {
		if s.ContentHash == "" {
			s.ContentHash = HashLessonSection(s)
		}
		seenSections[s.ID] = struct{}{}
		prevHash, exists := prevHashes[EntityKey{Type: EntityTypeSection, ID: s.ID}]
		switch {
		case !exists:
			diff.SectionsAdded = append(diff.SectionsAdded, s)
		case prevHash != s.ContentHash:
			diff.SectionsUpdated = append(diff.SectionsUpdated, s)
		default:
			diff.SectionsUnchanged = append(diff.SectionsUnchanged, s)
		}
	}

	seenAssessments := make(map[string]struct{}, len(curr.Assessments))
	for _, a := range curr.Assessments {
		if a.ContentHash == "" {
			a.ContentHash = HashAssessment(a)
		}
		seenAssessments[a.ID] = struct{}{}
		prevHash, exists := prevHashes[EntityKey{Type: EntityTypeAssessment, ID: a.ID}]
		switch {
		case !exists:
			diff.AssessmentsAdded = append(diff.AssessmentsAdded, a)
		case prevHash != a.ContentHash:
			diff.AssessmentsUpdated = append(diff.AssessmentsUpdated, a)
		default:
			diff.AssessmentsUnchanged = append(diff.AssessmentsUnchanged, a)
		}
	}

	for key := range prevHashes {
		switch key.Type {
		case EntityTypeCourse:
			if _, ok := seenCourses[key.ID]; !ok {
				diff.CoursesRemovedIDs = append(diff.CoursesRemovedIDs, key.ID)
			}
		case EntityTypeLesson:
			if _, ok := seenLessons[key.ID]; !ok {
				diff.LessonsRemovedIDs = append(diff.LessonsRemovedIDs, key.ID)
			}
		case EntityTypeSection:
			if _, ok := seenSections[key.ID]; !ok {
				diff.SectionsRemovedIDs = append(diff.SectionsRemovedIDs, key.ID)
			}
		case EntityTypeAssessment:
			if _, ok := seenAssessments[key.ID]; !ok {
				diff.AssessmentsRemovedIDs = append(diff.AssessmentsRemovedIDs, key.ID)
			}
		}
	}

	sort.Strings(diff.CoursesRemovedIDs)
	sort.Strings(diff.LessonsRemovedIDs)
	sort.Strings(diff.SectionsRemovedIDs)
	sort.Strings(diff.AssessmentsRemovedIDs)

	return diff
}

// HashCourse returns a deterministic SHA-256 hex digest of a Course's semantic fields,
// excluding scrape timestamps and transient metadata.
func HashCourse(c Course) string {
	return hashCanonical(struct {
		ID       string `json:"id"`
		RawTitle string `json:"raw_title"`
		Code     string `json:"code"`
		Term     string `json:"term"`
		Schedule string `json:"schedule"`
		URL      string `json:"url"`
		IsActive bool   `json:"is_active"`
	}{
		ID:       c.ID,
		RawTitle: c.RawTitle,
		Code:     c.Code,
		Term:     c.Term,
		Schedule: c.Schedule,
		URL:      c.URL,
		IsActive: c.IsActive,
	})
}

// HashLesson returns a deterministic SHA-256 hex digest of a Lesson's semantic fields.
func HashLesson(l Lesson) string {
	return hashCanonical(struct {
		ID           string `json:"id"`
		CourseID     string `json:"course_id"`
		Title        string `json:"title"`
		Position     int    `json:"position"`
		DateLabel    string `json:"date_label"`
		SectionCount int    `json:"section_count"`
		URL          string `json:"url"`
	}{
		ID:           l.ID,
		CourseID:     l.CourseID,
		Title:        l.Title,
		Position:     l.Position,
		DateLabel:    l.DateLabel,
		SectionCount: l.SectionCount,
		URL:          l.URL,
	})
}

// HashLessonSection returns a deterministic SHA-256 hex digest of a LessonSection's
// semantic fields. CoverImageURL is intentionally excluded because NEO LMS ?lmsauth=
// tokens rotate every session; CoverImageStorageKey (content-addressed sha256) is hashed instead.
func HashLessonSection(s LessonSection) string {
	links := make([]Link, len(s.Links))
	copy(links, s.Links)
	sort.Slice(links, func(i, j int) bool {
		if links[i].URL != links[j].URL {
			return links[i].URL < links[j].URL
		}
		return links[i].Text < links[j].Text
	})

	return hashCanonical(struct {
		ID                   string      `json:"id"`
		LessonID             string      `json:"lesson_id"`
		Title                string      `json:"title"`
		Position             int         `json:"position"`
		URL                  string      `json:"url"`
		ContentKind          ContentKind `json:"content_kind"`
		LinkedAssessmentID   string      `json:"linked_assessment_id"`
		BodyMarkdown         string      `json:"body_markdown"`
		Links                []Link      `json:"links"`
		CoverImageStorageKey string      `json:"cover_image_storage_key"`
	}{
		ID:                   s.ID,
		LessonID:             s.LessonID,
		Title:                s.Title,
		Position:             s.Position,
		URL:                  s.URL,
		ContentKind:          s.ContentKind,
		LinkedAssessmentID:   s.LinkedAssessmentID,
		BodyMarkdown:         s.BodyMarkdown,
		Links:                links,
		CoverImageStorageKey: s.CoverImageStorageKey,
	})
}

// HashAssessment returns a deterministic SHA-256 hex digest of an Assessment's semantic fields.
func HashAssessment(a Assessment) string {
	return hashCanonical(struct {
		ID                  string           `json:"id"`
		CourseID            string           `json:"course_id"`
		LessonID            string           `json:"lesson_id"`
		Kind                AssessmentKind   `json:"kind"`
		Category            string           `json:"category"`
		Title               string           `json:"title"`
		DescriptionMarkdown string           `json:"description_markdown"`
		URL                 string           `json:"url"`
		OpensAt             string           `json:"opens_at"`
		OpensRaw            string           `json:"opens_raw"`
		DueAt               string           `json:"due_at"`
		DueRaw              string           `json:"due_raw"`
		DueHasTime          bool             `json:"due_has_time"`
		TimerMinutes        *int             `json:"timer_minutes"`
		SubmissionStatus    SubmissionStatus `json:"submission_status"`
		SubmittedRaw        string           `json:"submitted_raw"`
	}{
		ID:                  a.ID,
		CourseID:            a.CourseID,
		LessonID:            a.LessonID,
		Kind:                a.Kind,
		Category:            a.Category,
		Title:               a.Title,
		DescriptionMarkdown: a.DescriptionMarkdown,
		URL:                 a.URL,
		OpensAt:             formatTimePtrUTC(a.OpensAt),
		OpensRaw:            a.OpensRaw,
		DueAt:               formatTimePtrUTC(a.DueAt),
		DueRaw:              a.DueRaw,
		DueHasTime:          a.DueHasTime,
		TimerMinutes:        a.TimerMinutes,
		SubmissionStatus:    a.SubmissionStatus,
		SubmittedRaw:        a.SubmittedRaw,
	})
}

func formatTimePtrUTC(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}

func hashCanonical(v any) string {
	data, _ := json.Marshal(v)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
