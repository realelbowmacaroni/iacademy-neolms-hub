package sink

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/model"
	"github.com/realelbowmacaroni/iacademy-neolms-hub/internal/repository"
)

// StudyHubConfig configures StudyHubNotionSink for the Notion "Study Hub" workspace.
type StudyHubConfig struct {
	Token              string
	APIBaseURL         string            // defaults to DefaultNotionAPIBaseURL
	NotionVersion      string            // defaults to DefaultNotionVersion
	LearningTopicsDBID string
	SchoolPlannerDBID  string
	NotesDBID          string
	CourseTemplateID   string
	ActiveSemester     string            // fallback semester label, e.g. "SM 2"
	TermMap            map[string]string // e.g. {"Term1": "SM 1", "Term2": "SM 2", "Term3": "SM 3"}
	CourseAllowlist    []string          // optional regex patterns to explicitly allow
	CourseDenylist     []string          // optional regex patterns to explicitly exclude
	MaxFileBytes       int64             // defaults to DefaultMaxFileBytes (20 MiB)
	FallbackBaseURL    string            // optional internal URL prefix for oversized file fallback callouts
	HTTPClient         *http.Client      // optional custom HTTP client (e.g. for httptest)
	MaxRetries         int               // defaults to DefaultMaxRetries
	BaseBackoff        time.Duration     // defaults to DefaultBaseBackoff
}

// StudyHubNotionSink implements SyncSink for the Notion "Study Hub" workspace
// (learning topics, school planner, and notes).
//
// Invariants:
//   - Never modifies Study Hub database schemas or overwrites course templates.
//   - Creates courses with template_id and NO children so Notion duplicates inline views.
//   - Preserves all user-owned properties (Done?, Tags, color code, Module, Self Study,
//     next review, custom covers, manual body notes).
//   - Never unchecks Done? on school planner tasks.
//   - Persists notion_sync_map and notion_file_upload_id immediately after each write
//     so recovery after partial failures never duplicates pages or uploads.
type StudyHubNotionSink struct {
	cfg            StudyHubConfig
	client         *NotionClient
	syncStore      repository.NotionSyncStore
	docUploadStore DocumentUploadStore
	blobStore      repository.BlobStore
	allowlist      []*regexp.Regexp
	denylist       []*regexp.Regexp
	loc            *time.Location
	now            func() time.Time

	// uploadCache caches storageKey -> notion_file_upload_id within the sink instance
	// as a secondary guard alongside DocumentUploadStore.
	uploadCache map[string]string
}

var _ SyncSink = (*StudyHubNotionSink)(nil)

// NewStudyHubNotionSink validates cfg and constructs a StudyHubNotionSink.
// If syncStore also implements DocumentUploadStore (e.g. PostgresRepo), it is
// automatically wired for persistent file upload ID reuse.
func NewStudyHubNotionSink(
	cfg StudyHubConfig,
	syncStore repository.NotionSyncStore,
	blobStore repository.BlobStore,
) (*StudyHubNotionSink, error) {
	if syncStore == nil {
		return nil, errors.New("notion sync store must not be nil")
	}
	if strings.TrimSpace(cfg.LearningTopicsDBID) == "" {
		return nil, errors.New("NOTION_LEARNING_TOPICS_DB_ID must not be empty")
	}
	if strings.TrimSpace(cfg.SchoolPlannerDBID) == "" {
		return nil, errors.New("NOTION_SCHOOL_PLANNER_DB_ID must not be empty")
	}
	if strings.TrimSpace(cfg.NotesDBID) == "" {
		return nil, errors.New("NOTION_NOTES_DB_ID must not be empty")
	}

	if cfg.MaxFileBytes <= 0 {
		cfg.MaxFileBytes = DefaultMaxFileBytes
	}
	if len(cfg.TermMap) == 0 {
		cfg.TermMap = map[string]string{
			"Term1": "SM 1",
			"Term2": "SM 2",
			"Term3": "SM 3",
		}
	}
	if strings.TrimSpace(cfg.ActiveSemester) == "" {
		cfg.ActiveSemester = "SM 2"
	}

	allowlist, err := compileFilterPatterns(cfg.CourseAllowlist)
	if err != nil {
		return nil, err
	}
	denylist, err := compileFilterPatterns(cfg.CourseDenylist)
	if err != nil {
		return nil, err
	}

	client, err := NewNotionClient(ClientConfig{
		BaseURL:       cfg.APIBaseURL,
		Token:         cfg.Token,
		NotionVersion: cfg.NotionVersion,
		HTTPClient:    cfg.HTTPClient,
		MaxRetries:    cfg.MaxRetries,
		BaseBackoff:   cfg.BaseBackoff,
	})
	if err != nil {
		return nil, err
	}

	s := &StudyHubNotionSink{
		cfg:         cfg,
		client:      client,
		syncStore:   syncStore,
		blobStore:   blobStore,
		allowlist:   allowlist,
		denylist:    denylist,
		loc:         model.ManilaLocation(),
		now:         func() time.Time { return time.Now().UTC() },
		uploadCache: make(map[string]string),
	}
	if dus, ok := syncStore.(DocumentUploadStore); ok {
		s.docUploadStore = dus
	}
	return s, nil
}

// SetDocumentUploadStore explicitly attaches a DocumentUploadStore for persisting
// lesson_documents.notion_file_upload_id across retries and restarts.
func (s *StudyHubNotionSink) SetDocumentUploadStore(store DocumentUploadStore) {
	s.docUploadStore = store
}

// Name returns "studyhub".
func (s *StudyHubNotionSink) Name() string {
	return "studyhub"
}

// Sync reconciles courses, assessments, and lesson sections from snap into Notion's
// Study Hub databases. It continues unaffected entities on per-entity failures,
// persisting notion_sync_map immediately after each write.
func (s *StudyHubNotionSink) Sync(ctx context.Context, snap model.Snapshot, _ model.SnapshotDiff) (SyncReport, error) {
	report := SyncReport{SinkName: s.Name()}

	if err := ctx.Err(); err != nil {
		return report, err
	}

	// Preload existing course page mappings so assessments and notes can resolve
	// course relations even on incremental or partial snapshots.
	coursePageIDs := make(map[string]string)
	existingCourses, err := s.syncStore.ListNotionSyncMappings(ctx, model.EntityTypeCourse)
	if err != nil {
		return report, fmt.Errorf("load existing course mappings: %w", err)
	}
	for _, m := range existingCourses {
		if m.NotionPageID != "" {
			coursePageIDs[m.EntityID] = m.NotionPageID
		}
	}

	// Track explicitly excluded courses in this snapshot so their assessments and
	// sections do not pollute school planner or notes.
	excludedCourses := make(map[string]bool)

	// 1. Sync active-term courses -> learning topics.
	for _, c := range snap.Courses {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		if !shouldSyncCourse(c, s.allowlist, s.denylist) {
			excludedCourses[c.ID] = true
			report.CoursesSkipped++
			continue
		}
		pageID, err := s.syncCourse(ctx, c, &report)
		if err != nil {
			if ctx.Err() != nil {
				return report, ctx.Err()
			}
			// Per-entity error already recorded in report and notion_sync_map.
			continue
		}
		if pageID != "" {
			coursePageIDs[c.ID] = pageID
		}
	}

	// 2. Sync assessments -> school planner.
	for _, a := range snap.Assessments {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		if excludedCourses[a.CourseID] {
			report.AssessmentsSkipped++
			continue
		}
		if err := s.syncAssessment(ctx, a, coursePageIDs[a.CourseID], &report); err != nil {
			if ctx.Err() != nil {
				return report, ctx.Err()
			}
			continue
		}
	}

	// Build lookup indexes for lessons and documents.
	lessonsByID := make(map[string]model.Lesson, len(snap.Lessons))
	for _, l := range snap.Lessons {
		lessonsByID[l.ID] = l
	}
	docsBySectionID := make(map[string][]model.LessonDocument)
	for _, d := range snap.Documents {
		docsBySectionID[d.SectionID] = append(docsBySectionID[d.SectionID], d)
	}

	// 3. Sync lesson sections -> notes (one page per non-assessment_link section).
	for _, sec := range snap.Sections {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		if sec.ContentKind == model.ContentKindAssessmentLink {
			report.NotesSkipped++
			continue
		}
		lesson, hasLesson := lessonsByID[sec.LessonID]
		if hasLesson && excludedCourses[lesson.CourseID] {
			report.NotesSkipped++
			continue
		}
		coursePageID := ""
		lessonTitle := ""
		if hasLesson {
			coursePageID = coursePageIDs[lesson.CourseID]
			lessonTitle = lesson.Title
		}

		if err := s.syncSection(ctx, sec, lessonTitle, coursePageID, docsBySectionID[sec.ID], &report); err != nil {
			if ctx.Err() != nil {
				return report, ctx.Err()
			}
			continue
		}
	}

	if report.HasErrors() {
		return report, fmt.Errorf("%w: %d entity error(s): %s", ErrPartialSync, len(report.Errors), report.ErrorSummary())
	}
	return report, nil
}

func (s *StudyHubNotionSink) syncCourse(ctx context.Context, c model.Course, report *SyncReport) (string, error) {
	hash := c.ContentHash
	if hash == "" {
		hash = model.HashCourse(c)
	}

	existing, err := s.syncStore.GetNotionSyncMapping(ctx, model.EntityTypeCourse, c.ID)
	if err != nil {
		s.recordError(report, model.EntityTypeCourse, c.ID, "get_mapping", err)
		return "", err
	}

	if existing != nil && existing.NotionPageID != "" &&
		existing.SyncStatus == model.NotionSyncStatusSynced &&
		existing.LastSyncedHash == hash {
		report.CoursesSkipped++
		return existing.NotionPageID, nil
	}

	props := map[string]any{
		"Name":     notionTitleProp(c.RawTitle),
		"Semester": notionSelectProp(resolveSemester(c, s.cfg.TermMap, s.cfg.ActiveSemester)),
	}
	if strings.TrimSpace(c.URL) != "" {
		props["NEO URL"] = notionURLProp(c.URL)
	}

	if existing != nil && existing.NotionPageID != "" {
		// Update LMS-owned properties ONLY; never overwrite cover, template views, or user-owned fields.
		if _, err := s.client.UpdatePage(ctx, existing.NotionPageID, UpdatePageRequest{
			Properties: props,
		}); err != nil {
			s.persistErrorMapping(ctx, model.EntityTypeCourse, c.ID, existing, s.cfg.LearningTopicsDBID, err)
			s.recordError(report, model.EntityTypeCourse, c.ID, "update_course", err)
			return existing.NotionPageID, err
		}
		if err := s.syncStore.UpsertNotionSyncMapping(ctx, model.NotionSyncMapping{
			EntityType:       model.EntityTypeCourse,
			EntityID:         c.ID,
			NotionPageID:     existing.NotionPageID,
			NotionDatabaseID: s.cfg.LearningTopicsDBID,
			LastSyncedHash:   hash,
			LastSyncedAt:     s.now(),
			SyncStatus:       model.NotionSyncStatusSynced,
			LastError:        "",
		}); err != nil {
			s.recordError(report, model.EntityTypeCourse, c.ID, "upsert_mapping", err)
			return existing.NotionPageID, err
		}
		report.CoursesUpdated++
		return existing.NotionPageID, nil
	}

	// Create new course page via native template_id with NO children and a curated public-domain cover.
	createReq := CreatePageRequest{
		Parent:     PageParent{DatabaseID: s.cfg.LearningTopicsDBID},
		Properties: props,
		Cover: &PageCover{
			Type:     "external",
			External: &ExternalFile{URL: selectCourseCover(c.ID)},
		},
		// Children MUST remain nil when using template_id so Notion duplicates inline views.
	}
	if tplID := strings.TrimSpace(s.cfg.CourseTemplateID); tplID != "" {
		createReq.Template = &PageTemplate{
			Type:       "template_id",
			TemplateID: tplID,
		}
	}

	page, err := s.client.CreatePage(ctx, createReq)
	if err != nil {
		s.persistErrorMapping(ctx, model.EntityTypeCourse, c.ID, existing, s.cfg.LearningTopicsDBID, err)
		s.recordError(report, model.EntityTypeCourse, c.ID, "create_course", err)
		return "", err
	}

	if err := s.syncStore.UpsertNotionSyncMapping(ctx, model.NotionSyncMapping{
		EntityType:       model.EntityTypeCourse,
		EntityID:         c.ID,
		NotionPageID:     page.ID,
		NotionDatabaseID: s.cfg.LearningTopicsDBID,
		LastSyncedHash:   hash,
		LastSyncedAt:     s.now(),
		SyncStatus:       model.NotionSyncStatusSynced,
		LastError:        "",
	}); err != nil {
		s.recordError(report, model.EntityTypeCourse, c.ID, "upsert_mapping", err)
		return page.ID, err
	}

	report.CoursesCreated++
	return page.ID, nil
}

func (s *StudyHubNotionSink) syncAssessment(ctx context.Context, a model.Assessment, coursePageID string, report *SyncReport) error {
	hash := a.ContentHash
	if hash == "" {
		hash = model.HashAssessment(a)
	}

	existing, err := s.syncStore.GetNotionSyncMapping(ctx, model.EntityTypeAssessment, a.ID)
	if err != nil {
		s.recordError(report, model.EntityTypeAssessment, a.ID, "get_mapping", err)
		return err
	}

	if existing != nil && existing.NotionPageID != "" &&
		existing.SyncStatus == model.NotionSyncStatusSynced &&
		existing.LastSyncedHash == hash {
		report.AssessmentsSkipped++
		return nil
	}

	props := map[string]any{
		"Name": notionTitleProp(a.Title),
		"Type": notionSelectProp(assessmentTypeLabel(a)),
	}
	if dueProp := buildAssessmentDueDate(a, s.loc); dueProp != nil {
		props["Due Date"] = dueProp
	}
	if coursePageID != "" {
		props["Course"] = notionRelationProp(coursePageID)
	}
	if strings.TrimSpace(a.URL) != "" {
		props["NEO URL"] = notionURLProp(a.URL)
	}
	// CRITICAL INVARIANT: Auto-check Done? when NEO reports submitted/completed,
	// but NEVER set Done? to false (omit it completely otherwise) so manual checks persist.
	if isAssessmentDone(a.SubmissionStatus) {
		props["Done?"] = notionCheckboxProp(true)
	}

	if existing != nil && existing.NotionPageID != "" {
		// Patch ONLY LMS-owned properties; preserve Tags, color code, Module, Done?, and manual body notes.
		if _, err := s.client.UpdatePage(ctx, existing.NotionPageID, UpdatePageRequest{
			Properties: props,
		}); err != nil {
			s.persistErrorMapping(ctx, model.EntityTypeAssessment, a.ID, existing, s.cfg.SchoolPlannerDBID, err)
			s.recordError(report, model.EntityTypeAssessment, a.ID, "update_assessment", err)
			return err
		}
		if err := s.syncStore.UpsertNotionSyncMapping(ctx, model.NotionSyncMapping{
			EntityType:       model.EntityTypeAssessment,
			EntityID:         a.ID,
			NotionPageID:     existing.NotionPageID,
			NotionDatabaseID: s.cfg.SchoolPlannerDBID,
			LastSyncedHash:   hash,
			LastSyncedAt:     s.now(),
			SyncStatus:       model.NotionSyncStatusSynced,
			LastError:        "",
		}); err != nil {
			s.recordError(report, model.EntityTypeAssessment, a.ID, "upsert_mapping", err)
			return err
		}
		report.AssessmentsUpdated++
		return nil
	}

	var children []any
	if a.TimerMinutes != nil && *a.TimerMinutes > 0 {
		children = append(children, notionParagraphBlocks(fmt.Sprintf("Quiz time limit: %d minutes", *a.TimerMinutes))...)
	}
	if strings.TrimSpace(a.DescriptionMarkdown) != "" {
		children = append(children, notionParagraphBlocks(a.DescriptionMarkdown)...)
	}

	page, err := s.client.CreatePage(ctx, CreatePageRequest{
		Parent:     PageParent{DatabaseID: s.cfg.SchoolPlannerDBID},
		Properties: props,
		Children:   children,
	})
	if err != nil {
		s.persistErrorMapping(ctx, model.EntityTypeAssessment, a.ID, existing, s.cfg.SchoolPlannerDBID, err)
		s.recordError(report, model.EntityTypeAssessment, a.ID, "create_assessment", err)
		return err
	}

	if err := s.syncStore.UpsertNotionSyncMapping(ctx, model.NotionSyncMapping{
		EntityType:       model.EntityTypeAssessment,
		EntityID:         a.ID,
		NotionPageID:     page.ID,
		NotionDatabaseID: s.cfg.SchoolPlannerDBID,
		LastSyncedHash:   hash,
		LastSyncedAt:     s.now(),
		SyncStatus:       model.NotionSyncStatusSynced,
		LastError:        "",
	}); err != nil {
		s.recordError(report, model.EntityTypeAssessment, a.ID, "upsert_mapping", err)
		return err
	}

	report.AssessmentsCreated++
	return nil
}

func (s *StudyHubNotionSink) syncSection(
	ctx context.Context,
	sec model.LessonSection,
	lessonTitle string,
	coursePageID string,
	docs []model.LessonDocument,
	report *SyncReport,
) error {
	hash := sectionSyncHash(sec, docs)

	existing, err := s.syncStore.GetNotionSyncMapping(ctx, model.EntityTypeSection, sec.ID)
	if err != nil {
		s.recordError(report, model.EntityTypeSection, sec.ID, "get_mapping", err)
		return err
	}

	if existing != nil && existing.NotionPageID != "" &&
		existing.SyncStatus == model.NotionSyncStatusSynced &&
		existing.LastSyncedHash == hash {
		report.NotesSkipped++
		return nil
	}

	// Separate inline cover image doc from PDF/file attachment docs.
	var coverDoc *model.LessonDocument
	var attachmentDocs []model.LessonDocument
	for i := range docs {
		if docs[i].Source == model.DocumentSourceInlineImage {
			if coverDoc == nil {
				d := docs[i]
				coverDoc = &d
			}
			continue
		}
		attachmentDocs = append(attachmentDocs, docs[i])
	}

	var partialErrs []string

	// Resolve or upload section cover image (reusing persisted notion_file_upload_id).
	var pageCover *PageCover
	var coverNewlyUploaded bool
	var coverFallbackBlock map[string]any
	coverStorageKey := sec.CoverImageStorageKey
	if coverStorageKey == "" && coverDoc != nil {
		coverStorageKey = coverDoc.StorageKey
	}
	if coverStorageKey != "" {
		uploadID, newlyUp, fallbackBlk, err := s.resolveOrUploadCover(ctx, sec, coverDoc, coverStorageKey, report)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			partialErrs = append(partialErrs, fmt.Sprintf("cover upload: %v", err))
			s.recordError(report, model.EntityTypeSection, sec.ID, "upload_cover", err)
		} else if uploadID != "" {
			coverNewlyUploaded = newlyUp
			pageCover = &PageCover{
				Type:       "file_upload",
				FileUpload: &FileUploadRef{ID: uploadID},
			}
		} else if fallbackBlk != nil {
			coverFallbackBlock = fallbackBlk
		}
	}

	// Resolve or upload PDF/file attachments.
	// Track which blocks are newly uploaded vs already uploaded so updates never duplicate blocks.
	var allAttachmentBlocks []any
	var newAttachmentBlocks []any
	if coverFallbackBlock != nil {
		allAttachmentBlocks = append(allAttachmentBlocks, coverFallbackBlock)
		newAttachmentBlocks = append(newAttachmentBlocks, coverFallbackBlock)
	}

	for _, doc := range attachmentDocs {
		if doc.StorageKey == "" {
			continue
		}
		blk, newlyCreated, err := s.resolveOrUploadDocument(ctx, doc, report)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			partialErrs = append(partialErrs, fmt.Sprintf("file %s: %v", doc.Filename, err))
			s.recordError(report, model.EntityTypeSection, sec.ID, "upload_file", err)
			continue
		}
		if blk != nil {
			allAttachmentBlocks = append(allAttachmentBlocks, blk)
			if newlyCreated {
				newAttachmentBlocks = append(newAttachmentBlocks, blk)
			}
		}
	}

	props := map[string]any{
		"Name": notionTitleProp(sec.Title),
	}
	if coursePageID != "" {
		props["Course"] = notionRelationProp(coursePageID)
	}
	if strings.TrimSpace(lessonTitle) != "" {
		props["Lesson"] = notionRichTextProp(lessonTitle)
	}
	if strings.TrimSpace(sec.URL) != "" {
		props["NEO URL"] = notionURLProp(sec.URL)
	}

	if existing != nil && existing.NotionPageID != "" {
		// Update LMS-owned properties only; preserve Tags, next review, Module, custom covers, and manual notes.
		// Only attach Cover on update if a new cover was uploaded or we are recovering from a prior error.
		updateReq := UpdatePageRequest{
			Properties: props,
		}
		if pageCover != nil && (coverNewlyUploaded || existing.SyncStatus == model.NotionSyncStatusError) {
			updateReq.Cover = pageCover
		}
		if _, err := s.client.UpdatePage(ctx, existing.NotionPageID, updateReq); err != nil {
			s.persistErrorMapping(ctx, model.EntityTypeSection, sec.ID, existing, s.cfg.NotesDBID, err)
			s.recordError(report, model.EntityTypeSection, sec.ID, "update_note", err)
			return err
		}
		// Append ONLY newly uploaded/fallback attachment blocks so existing manual notes
		// and previously attached PDFs are never duplicated or clobbered.
		if len(newAttachmentBlocks) > 0 {
			if err := s.client.AppendBlockChildren(ctx, existing.NotionPageID, newAttachmentBlocks); err != nil {
				s.persistErrorMapping(ctx, model.EntityTypeSection, sec.ID, existing, s.cfg.NotesDBID, err)
				s.recordError(report, model.EntityTypeSection, sec.ID, "append_attachments", err)
				return err
			}
		}

		mapping := model.NotionSyncMapping{
			EntityType:       model.EntityTypeSection,
			EntityID:         sec.ID,
			NotionPageID:     existing.NotionPageID,
			NotionDatabaseID: s.cfg.NotesDBID,
			LastSyncedHash:   hash,
			LastSyncedAt:     s.now(),
			SyncStatus:       model.NotionSyncStatusSynced,
			LastError:        "",
		}
		if len(partialErrs) > 0 {
			mapping.SyncStatus = model.NotionSyncStatusError
			mapping.LastSyncedHash = existing.LastSyncedHash
			mapping.LastError = strings.Join(partialErrs, "; ")
		}
		if err := s.syncStore.UpsertNotionSyncMapping(ctx, mapping); err != nil {
			s.recordError(report, model.EntityTypeSection, sec.ID, "upsert_mapping", err)
			return err
		}
		if len(partialErrs) == 0 {
			report.NotesUpdated++
		}
		return nil
	}

	// Build initial body children for newly created notes page.
	var children []any
	children = append(children, notionParagraphBlocks(sec.BodyMarkdown)...)
	children = append(children, notionLinkBookmarkBlocks(sec.Links)...)
	children = append(children, allAttachmentBlocks...)

	page, err := s.client.CreatePage(ctx, CreatePageRequest{
		Parent:     PageParent{DatabaseID: s.cfg.NotesDBID},
		Properties: props,
		Cover:      pageCover,
		Children:   children,
	})
	if err != nil {
		s.persistErrorMapping(ctx, model.EntityTypeSection, sec.ID, existing, s.cfg.NotesDBID, err)
		s.recordError(report, model.EntityTypeSection, sec.ID, "create_note", err)
		return err
	}

	// Immediately persist the newly created NotionPageID even if an attachment failed,
	// so recovery retries will PATCH this page rather than creating a duplicate page!
	mapping := model.NotionSyncMapping{
		EntityType:       model.EntityTypeSection,
		EntityID:         sec.ID,
		NotionPageID:     page.ID,
		NotionDatabaseID: s.cfg.NotesDBID,
		LastSyncedHash:   hash,
		LastSyncedAt:     s.now(),
		SyncStatus:       model.NotionSyncStatusSynced,
		LastError:        "",
	}
	if len(partialErrs) > 0 {
		mapping.SyncStatus = model.NotionSyncStatusError
		mapping.LastSyncedHash = ""
		mapping.LastError = strings.Join(partialErrs, "; ")
	}
	if err := s.syncStore.UpsertNotionSyncMapping(ctx, mapping); err != nil {
		s.recordError(report, model.EntityTypeSection, sec.ID, "upsert_mapping", err)
		return err
	}

	if len(partialErrs) == 0 {
		report.NotesCreated++
	}
	return nil
}

func (s *StudyHubNotionSink) resolveOrUploadCover(
	ctx context.Context,
	sec model.LessonSection,
	coverDoc *model.LessonDocument,
	storageKey string,
	report *SyncReport,
) (uploadID string, newlyUploaded bool, fallbackBlock map[string]any, err error) {
	// 1. Check existing upload ID from document, persistent store, or in-memory cache.
	if coverDoc != nil {
		if id, ok := s.lookupExistingUploadID(ctx, *coverDoc); ok {
			report.FilesReused++
			return id, false, nil, nil
		}
	} else if id, ok := s.uploadCache[storageKey]; ok && id != "" {
		report.FilesReused++
		return id, false, nil, nil
	}

	if s.blobStore == nil {
		return "", false, nil, errors.New("blob store is nil; cannot read cover image")
	}

	data, err := s.blobStore.Get(ctx, storageKey)
	if err != nil {
		return "", false, nil, fmt.Errorf("read cover blob %s: %w", storageKey, err)
	}

	filename := filepath.Base(storageKey)
	if coverDoc != nil && strings.TrimSpace(coverDoc.Filename) != "" {
		filename = coverDoc.Filename
	}

	if int64(len(data)) > s.cfg.MaxFileBytes {
		doc := model.LessonDocument{
			ID:         sec.ID + "-cover",
			SectionID:  sec.ID,
			Filename:   filename,
			StorageKey: storageKey,
			SizeBytes:  int64(len(data)),
		}
		if coverDoc != nil {
			doc = *coverDoc
		}
		report.FilesFallback++
		return "", false, notionOversizedFallbackBlock(doc, int64(len(data)), s.cfg.MaxFileBytes, s.cfg.FallbackBaseURL), nil
	}

	contentType := detectContentType(filename, "image/png")
	uploadID, err = s.client.UploadFile(ctx, filename, contentType, data)
	if err != nil {
		return "", false, nil, err
	}

	s.uploadCache[storageKey] = uploadID
	if coverDoc != nil && s.docUploadStore != nil {
		_ = s.docUploadStore.SetDocumentNotionFileUploadID(ctx, coverDoc.ID, uploadID)
	}
	report.FilesUploaded++
	return uploadID, true, nil, nil
}

func (s *StudyHubNotionSink) resolveOrUploadDocument(
	ctx context.Context,
	doc model.LessonDocument,
	report *SyncReport,
) (block map[string]any, newlyUploaded bool, err error) {
	// 1. Reuse persisted upload ID if already uploaded.
	if existingID, ok := s.lookupExistingUploadID(ctx, doc); ok {
		report.FilesReused++
		return notionFileUploadBlock(existingID, doc.Filename), false, nil
	}

	// 2. Fast-path oversized check using known SizeBytes before reading large blobs into memory.
	if doc.SizeBytes > s.cfg.MaxFileBytes {
		report.FilesFallback++
		return notionOversizedFallbackBlock(doc, doc.SizeBytes, s.cfg.MaxFileBytes, s.cfg.FallbackBaseURL), true, nil
	}

	if s.blobStore == nil {
		return nil, false, errors.New("blob store is nil; cannot read document")
	}

	data, err := s.blobStore.Get(ctx, doc.StorageKey)
	if err != nil {
		return nil, false, fmt.Errorf("read document blob %s: %w", doc.StorageKey, err)
	}

	// 3. Authoritative oversized check on actual byte length.
	if int64(len(data)) > s.cfg.MaxFileBytes {
		report.FilesFallback++
		return notionOversizedFallbackBlock(doc, int64(len(data)), s.cfg.MaxFileBytes, s.cfg.FallbackBaseURL), true, nil
	}

	filename := strings.TrimSpace(doc.Filename)
	if filename == "" {
		filename = filepath.Base(doc.StorageKey)
	}
	contentType := detectContentType(filename, "application/pdf")

	uploadID, err := s.client.UploadFile(ctx, filename, contentType, data)
	if err != nil {
		return nil, false, err
	}

	if doc.StorageKey != "" {
		s.uploadCache[doc.StorageKey] = uploadID
	}
	if s.docUploadStore != nil && doc.ID != "" {
		_ = s.docUploadStore.SetDocumentNotionFileUploadID(ctx, doc.ID, uploadID)
	}

	report.FilesUploaded++
	return notionFileUploadBlock(uploadID, filename), true, nil
}

func (s *StudyHubNotionSink) lookupExistingUploadID(ctx context.Context, doc model.LessonDocument) (string, bool) {
	if id := strings.TrimSpace(doc.NotionFileUploadID); id != "" {
		return id, true
	}
	if s.docUploadStore != nil && doc.ID != "" {
		if id, err := s.docUploadStore.GetDocumentNotionFileUploadID(ctx, doc.ID); err == nil && strings.TrimSpace(id) != "" {
			return strings.TrimSpace(id), true
		}
	}
	if doc.StorageKey != "" {
		if id, ok := s.uploadCache[doc.StorageKey]; ok && id != "" {
			return id, true
		}
	}
	return "", false
}

func (s *StudyHubNotionSink) persistErrorMapping(
	ctx context.Context,
	entityType model.EntityType,
	entityID string,
	existing *model.NotionSyncMapping,
	dbID string,
	syncErr error,
) {
	pageID := ""
	lastHash := ""
	if existing != nil {
		pageID = existing.NotionPageID
		lastHash = existing.LastSyncedHash
		if existing.NotionDatabaseID != "" {
			dbID = existing.NotionDatabaseID
		}
	}
	_ = s.syncStore.UpsertNotionSyncMapping(ctx, model.NotionSyncMapping{
		EntityType:       entityType,
		EntityID:         entityID,
		NotionPageID:     pageID,
		NotionDatabaseID: dbID,
		LastSyncedHash:   lastHash,
		LastSyncedAt:     s.now(),
		SyncStatus:       model.NotionSyncStatusError,
		LastError:        syncErr.Error(),
	})
}

func (s *StudyHubNotionSink) recordError(report *SyncReport, entityType model.EntityType, entityID, op string, err error) {
	report.Errors = append(report.Errors, EntityError{
		EntityType: entityType,
		EntityID:   entityID,
		Operation:  op,
		Err:        err.Error(),
	})
}
